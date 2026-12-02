package server

// Single sign-on through any OpenID Connect provider (tested with Zitadel).
//
//   - Dashboard: GET /auth/login redirects to the provider (authorization code + PKCE),
//     /auth/callback verifies the ID token and hands the browser an ogm session key.
//   - CLI: POST /v1/auth/device starts the provider's device flow; the CLI polls
//     POST /v1/auth/device/token until the user approves, then gets a session key.
//   - Scripts and service accounts: a JWT issued by the provider (an ID token, or a JWT
//     access token whose audience is the client ID) is accepted directly as a Bearer token.
//
// The first sign-in creates the ogm user (with a personal project, and membership of
// "default"). Identities are keyed by (issuer, subject), never by name or email, so an
// IdP account can never take over an existing ogm user. Roles come from the token: with
// OIDCRequiredRole set, users without it are refused; with OIDCAdminRole set, holding it
// makes the user a cluster admin and losing it demotes them at their next sign-in.

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/old-stock/open-gpu-mesh/internal/api"
	"github.com/old-stock/open-gpu-mesh/internal/store"
)

const ssoSchema = `
CREATE TABLE IF NOT EXISTS oidc_identities(issuer TEXT NOT NULL, subject TEXT NOT NULL, user_id TEXT NOT NULL,
  email TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL, last_login INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(issuer, subject));
CREATE TABLE IF NOT EXISTS sessions(key_hash TEXT PRIMARY KEY, user_id TEXT NOT NULL, kind TEXT NOT NULL,
  expires INTEGER NOT NULL, created INTEGER NOT NULL);`

const sessionPrefix = "ogms_"

// minDeviceInterval is the shortest the hub polls the provider for one device login.
var minDeviceInterval = 5 * time.Second

// SSOConfig configures OpenID Connect sign-in. Issuer and ClientID enable it.
type SSOConfig struct {
	Issuer       string        // e.g. https://auth.example.com (Zitadel instance URL)
	ClientID     string        // the OIDC application's client ID
	ClientSecret string        // optional (PKCE is always used, so public clients work)
	Scopes       []string      // extra scopes; openid, profile, email are always requested
	Audiences    []string      // extra accepted audiences for Bearer JWTs (besides ClientID)
	RolesClaim   string        // claim holding roles; default: Zitadel's role claims, "roles", "groups"
	AdminRole    string        // role that makes a user a cluster admin
	RequiredRole string        // role a user must have to sign in at all
	SessionTTL   time.Duration // lifetime of session keys (default 7 days)
	Name         string        // button label in the dashboard (default "SSO")
}

func (c SSOConfig) enabled() bool { return c.Issuer != "" && c.ClientID != "" }

type sso struct {
	s   *Server
	cfg SSOConfig

	mu       sync.Mutex
	provider *oidc.Provider
	deviceEP string
	lastTry  time.Time

	pending map[string]authPending   // state -> browser login in flight
	devices map[string]devicePending // handle -> CLI login in flight
}

type authPending struct {
	verifier, nonce string
	expires         time.Time
}

type devicePending struct {
	deviceCode string
	interval   time.Duration
	nextPoll   time.Time
	expires    time.Time
}

func (s *Server) initSSO() error {
	if _, err := s.st.DB.Exec(ssoSchema); err != nil {
		return err
	}
	c := s.cfg.SSO
	if !c.enabled() {
		return nil
	}
	c.Issuer = strings.TrimRight(c.Issuer, "/")
	if c.SessionTTL <= 0 {
		c.SessionTTL = 7 * 24 * time.Hour
	}
	if c.Name == "" {
		c.Name = "SSO"
	}
	s.sso = &sso{s: s, cfg: c, pending: map[string]authPending{}, devices: map[string]devicePending{}}
	return nil
}

// prov discovers the provider lazily (and again after a failure, at most every 10s), so
// the hub starts even while the identity provider is down.
func (o *sso) prov(ctx context.Context) (*oidc.Provider, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider != nil {
		return o.provider, nil
	}
	if time.Since(o.lastTry) < 10*time.Second {
		return nil, errors.New("identity provider unavailable (retrying)")
	}
	o.lastTry = time.Now()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, o.s.http), o.cfg.Issuer)
	if err != nil {
		o.s.log.Warn("sso: provider discovery failed", "issuer", o.cfg.Issuer, "err", err)
		return nil, fmt.Errorf("identity provider unavailable: %w", err)
	}
	var extra struct {
		Device string `json:"device_authorization_endpoint"`
	}
	_ = p.Claims(&extra)
	o.provider, o.deviceEP = p, extra.Device
	return p, nil
}

func (o *sso) oauth(p *oidc.Provider) *oauth2.Config {
	scopes := append([]string{oidc.ScopeOpenID, "profile", "email"}, o.cfg.Scopes...)
	return &oauth2.Config{ClientID: o.cfg.ClientID, ClientSecret: o.cfg.ClientSecret, Endpoint: p.Endpoint(),
		RedirectURL: o.s.cfg.PublicURL + "/auth/callback", Scopes: scopes}
}

// verify checks a provider-issued JWT (signature, issuer, expiry, audience) and returns its claims.
func (o *sso) verify(ctx context.Context, raw string) (*oidc.IDToken, map[string]any, error) {
	p, err := o.prov(ctx)
	if err != nil {
		return nil, nil, err
	}
	tok, err := p.Verifier(&oidc.Config{SkipClientIDCheck: true}).Verify(oidc.ClientContext(ctx, o.s.http), raw)
	if err != nil {
		return nil, nil, err
	}
	okAud := false
	for _, a := range tok.Audience {
		if a == o.cfg.ClientID || slices.Contains(o.cfg.Audiences, a) {
			okAud = true
		}
	}
	if !okAud {
		return nil, nil, errors.New("token audience does not include this hub's client ID")
	}
	claims := map[string]any{}
	if err := tok.Claims(&claims); err != nil {
		return nil, nil, err
	}
	return tok, claims, nil
}

// rolesFrom extracts role names from the token. Zitadel puts project roles in
// urn:zitadel:iam:org:project:roles (and :project:{id}:roles) as objects keyed by role;
// other providers use "roles" or "groups" string arrays.
func rolesFrom(claims map[string]any, claim string) []string {
	set := map[string]bool{}
	add := func(v any) {
		switch t := v.(type) {
		case []any:
			for _, x := range t {
				if s, ok := x.(string); ok {
					set[s] = true
				}
			}
		case map[string]any:
			for k := range t {
				set[k] = true
			}
		case string:
			for _, s := range strings.Fields(strings.ReplaceAll(t, ",", " ")) {
				set[s] = true
			}
		}
	}
	if claim != "" {
		add(claims[claim])
	} else {
		for k, v := range claims {
			if k == "roles" || k == "groups" || (strings.HasPrefix(k, "urn:zitadel:iam:org:project:") && strings.HasSuffix(k, ":roles")) {
				add(v)
			}
		}
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

var nonLabel = regexp.MustCompile(`[^a-z0-9-]+`)

// userNameFor turns a preferred username or email into a free ogm user name.
func (s *Server) userNameFor(claims map[string]any) string {
	base := ""
	for _, k := range []string{"preferred_username", "email", "name", "sub"} {
		if v, _ := claims[k].(string); v != "" {
			base = v
			break
		}
	}
	if i := strings.IndexByte(base, '@'); i > 0 {
		base = base[:i]
	}
	base = strings.Trim(nonLabel.ReplaceAllString(strings.ToLower(base), "-"), "-")
	if len(base) > 28 {
		base = strings.Trim(base[:28], "-")
	}
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "u-" + base
	}
	if len(base) < 2 {
		base += "x"
	}
	for i := 1; i < 1000; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		if !api.ValidName(name) {
			continue
		}
		if _, err := s.st.UserByName(name); errors.Is(err, store.ErrNotFound) {
			var n int
			_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM projects WHERE name=?`, name).Scan(&n)
			if n == 0 {
				return name
			}
		}
	}
	return "u-" + strings.ToLower(store.NewSecret(6))
}

// ssoUser maps a verified identity to an ogm user, creating it on first sign-in and
// applying the role policy.
func (s *Server) ssoUser(iss, sub string, claims map[string]any) (*store.UserRow, error) {
	o := s.sso
	roles := rolesFrom(claims, o.cfg.RolesClaim)
	if o.cfg.RequiredRole != "" && !slices.Contains(roles, o.cfg.RequiredRole) {
		return nil, fmt.Errorf("your account does not have the %q role for this cluster; ask an administrator", o.cfg.RequiredRole)
	}
	email, _ := claims["email"].(string)
	var uid string
	err := s.st.DB.QueryRow(`SELECT user_id FROM oidc_identities WHERE issuer=? AND subject=?`, iss, sub).Scan(&uid)
	var u *store.UserRow
	if err == nil {
		if u, err = s.st.UserByID(uid); err != nil {
			return nil, errors.New("your ogm account was deleted; ask an administrator")
		}
	} else {
		s.mu.Lock() // serialise name allocation
		role := "member"
		if o.cfg.AdminRole != "" && slices.Contains(roles, o.cfg.AdminRole) {
			role = "admin"
		}
		name := s.userNameFor(claims)
		u, _, err = s.st.CreateUser(name, role, s.cfg.StarterCredits)
		if err == nil {
			_, err = s.st.DB.Exec(`INSERT INTO oidc_identities(issuer,subject,user_id,email,created) VALUES(?,?,?,?,?)`, iss, sub, u.ID, email, store.Now())
		}
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		_ = s.createProject(u.Name, u.ID)
		_, _ = s.st.DB.Exec(`INSERT OR IGNORE INTO project_members(project,user_id) VALUES('default',?)`, u.ID)
		s.st.AddEvent("", "", "", "", "user.sso_signup", fmt.Sprintf("User %s created by single sign-on (%s)", u.Name, email))
	}
	if o.cfg.AdminRole != "" {
		want := "member"
		if slices.Contains(roles, o.cfg.AdminRole) {
			want = "admin"
		}
		if u.Role != want {
			_, _ = s.st.DB.Exec(`UPDATE users SET role=? WHERE id=?`, want, u.ID)
			s.st.AddEvent("", "", "", "", "user.role", fmt.Sprintf("User %s is now %s (from identity provider roles)", u.Name, want))
			u.Role = want
		}
	}
	_, _ = s.st.DB.Exec(`UPDATE oidc_identities SET last_login=?, email=? WHERE issuer=? AND subject=?`, store.Now(), email, iss, sub)
	return u, nil
}

func (s *Server) newSession(userID, kind string) (string, error) {
	key := sessionPrefix + store.NewSecret(24)
	exp := time.Now().Add(s.sso.cfg.SessionTTL).UnixMilli()
	_, err := s.st.DB.Exec(`INSERT INTO sessions(key_hash,user_id,kind,expires,created) VALUES(?,?,?,?,?)`, store.Hash(key), userID, kind, exp, store.Now())
	_, _ = s.st.DB.Exec(`DELETE FROM sessions WHERE expires<?`, store.Now())
	return key, err
}

// resolveSession maps an ogms_ key to its user (unscoped: a session acts as the user).
func (s *Server) resolveSession(key string) (*store.UserRow, string) {
	var uid string
	var exp int64
	if err := s.st.DB.QueryRow(`SELECT user_id,expires FROM sessions WHERE key_hash=?`, store.Hash(key)).Scan(&uid, &exp); err != nil {
		return nil, "invalid or revoked session"
	}
	if store.Now() > exp {
		return nil, "session expired; sign in again"
	}
	u, err := s.st.UserByID(uid)
	if err != nil {
		return nil, "session user no longer exists"
	}
	return u, ""
}

// resolveOIDCBearer accepts a JWT from the configured provider. ok=false means the token
// is not from that provider (so other JWT checks should run).
func (s *Server) resolveOIDCBearer(raw string) (u *store.UserRow, why string, ok bool) {
	if s.sso == nil {
		return nil, "", false
	}
	parts := strings.Split(raw, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, "", false
	}
	var peek struct {
		Iss string `json:"iss"`
	}
	if json.Unmarshal(payload, &peek) != nil || strings.TrimRight(peek.Iss, "/") != s.sso.cfg.Issuer {
		return nil, "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tok, claims, err := s.sso.verify(ctx, raw)
	if err != nil {
		return nil, "invalid identity provider token: " + err.Error(), true
	}
	// Access tokens usually carry no profile claims; for a first sign-in, ask userinfo
	// for a readable name (best effort).
	if claims["preferred_username"] == nil && claims["email"] == nil && claims["name"] == nil {
		var known int
		_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM oidc_identities WHERE issuer=? AND subject=?`, tok.Issuer, tok.Subject).Scan(&known)
		if p, perr := s.sso.prov(ctx); known == 0 && perr == nil {
			if ui, err := p.UserInfo(oidc.ClientContext(ctx, s.http), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: raw})); err == nil && ui.Subject == tok.Subject {
				var extra map[string]any
				if ui.Claims(&extra) == nil {
					for _, k := range []string{"preferred_username", "email", "name"} {
						if v, ok := extra[k].(string); ok && v != "" {
							claims[k] = v
						}
					}
				}
			}
		}
	}
	u, err = s.ssoUser(tok.Issuer, tok.Subject, claims)
	if err != nil {
		return nil, err.Error(), true
	}
	return u, "", true
}

func (o *sso) sweep() {
	now := time.Now()
	for k, v := range o.pending {
		if now.After(v.expires) {
			delete(o.pending, k)
		}
	}
	for k, v := range o.devices {
		if now.After(v.expires) {
			delete(o.devices, k)
		}
	}
}

const ssoStateCookie = "ogm_sso_state"

func (s *Server) registerSSORoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/auth/config", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{"sso": s.sso != nil}
		if s.sso != nil {
			out["name"], out["issuer"] = s.sso.cfg.Name, s.sso.cfg.Issuer
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("DELETE /v1/auth/session", func(w http.ResponseWriter, r *http.Request) {
		k := apiKeyFrom(r)
		if !strings.HasPrefix(k, sessionPrefix) {
			problem(w, http.StatusBadRequest, "bad request", "not a session key")
			return
		}
		_, _ = s.st.DB.Exec(`DELETE FROM sessions WHERE key_hash=?`, store.Hash(k))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /auth/login", func(w http.ResponseWriter, r *http.Request) {
		if s.sso == nil {
			http.NotFound(w, r)
			return
		}
		p, err := s.sso.prov(r.Context())
		if err != nil {
			ssoErrorPage(w, http.StatusBadGateway, err.Error())
			return
		}
		state, nonce, verifier := store.NewSecret(16), store.NewSecret(16), oauth2.GenerateVerifier()
		s.sso.mu.Lock()
		s.sso.sweep()
		if len(s.sso.pending) > 10000 {
			s.sso.mu.Unlock()
			ssoErrorPage(w, http.StatusServiceUnavailable, "too many sign-ins in progress; try again shortly")
			return
		}
		s.sso.pending[state] = authPending{verifier: verifier, nonce: nonce, expires: time.Now().Add(10 * time.Minute)}
		s.sso.mu.Unlock()
		// Bind the login to this browser, so a victim cannot be signed in as an attacker.
		http.SetCookie(w, &http.Cookie{Name: ssoStateCookie, Value: state, Path: "/auth/", MaxAge: 600, HttpOnly: true,
			SameSite: http.SameSiteLaxMode, Secure: strings.HasPrefix(s.cfg.PublicURL, "https://")})
		http.Redirect(w, r, s.sso.oauth(p).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), http.StatusFound)
	})
	mux.HandleFunc("GET /auth/callback", func(w http.ResponseWriter, r *http.Request) {
		if s.sso == nil {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if e := q.Get("error"); e != "" {
			ssoErrorPage(w, http.StatusUnauthorized, "sign-in failed: "+e+" "+q.Get("error_description"))
			return
		}
		state := q.Get("state")
		c, err := r.Cookie(ssoStateCookie)
		if err != nil || state == "" || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
			ssoErrorPage(w, http.StatusBadRequest, "sign-in state mismatch; start again from the dashboard")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: ssoStateCookie, Path: "/auth/", MaxAge: -1})
		s.sso.mu.Lock()
		pend, ok := s.sso.pending[state]
		delete(s.sso.pending, state)
		s.sso.mu.Unlock()
		if !ok || time.Now().After(pend.expires) {
			ssoErrorPage(w, http.StatusBadRequest, "sign-in expired; start again from the dashboard")
			return
		}
		p, err := s.sso.prov(r.Context())
		if err != nil {
			ssoErrorPage(w, http.StatusBadGateway, err.Error())
			return
		}
		ctx := context.WithValue(r.Context(), oauth2.HTTPClient, s.http)
		tok, err := s.sso.oauth(p).Exchange(ctx, q.Get("code"), oauth2.VerifierOption(pend.verifier))
		if err != nil {
			ssoErrorPage(w, http.StatusBadGateway, "could not redeem the sign-in code: "+err.Error())
			return
		}
		rawID, _ := tok.Extra("id_token").(string)
		idt, claims, err := s.sso.verify(r.Context(), rawID)
		if err != nil {
			ssoErrorPage(w, http.StatusUnauthorized, "invalid ID token: "+err.Error())
			return
		}
		if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(pend.nonce)) != 1 {
			ssoErrorPage(w, http.StatusUnauthorized, "ID token nonce mismatch")
			return
		}
		u, err := s.ssoUser(idt.Issuer, idt.Subject, claims)
		if err != nil {
			ssoErrorPage(w, http.StatusForbidden, err.Error())
			return
		}
		key, err := s.newSession(u.ID, "web")
		if err != nil {
			ssoErrorPage(w, http.StatusInternalServerError, err.Error())
			return
		}
		// The fragment never reaches a server or a Referer header.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, "/#sso="+url.QueryEscape(key)+"&project="+url.QueryEscape(u.Name), http.StatusFound)
	})

	mux.HandleFunc("POST /v1/auth/device", func(w http.ResponseWriter, r *http.Request) {
		if s.sso == nil {
			problem(w, http.StatusNotFound, "not found", "single sign-on is not configured on this hub")
			return
		}
		p, err := s.sso.prov(r.Context())
		if err != nil {
			problem(w, http.StatusBadGateway, "identity provider unavailable", err.Error())
			return
		}
		if s.sso.deviceEP == "" {
			problem(w, http.StatusNotImplemented, "not supported", "the identity provider does not offer the device authorization flow")
			return
		}
		cfg := s.sso.oauth(p)
		cfg.Endpoint.DeviceAuthURL = s.sso.deviceEP
		da, err := cfg.DeviceAuth(context.WithValue(r.Context(), oauth2.HTTPClient, s.http))
		if err != nil {
			problem(w, http.StatusBadGateway, "device authorization failed", err.Error()+" (is the device code grant enabled for the application?)")
			return
		}
		iv := time.Duration(da.Interval) * time.Second
		if iv < minDeviceInterval {
			iv = minDeviceInterval
		}
		exp := da.Expiry
		if exp.IsZero() {
			exp = time.Now().Add(10 * time.Minute)
		}
		handle := "dev_" + store.NewSecret(16)
		s.sso.mu.Lock()
		s.sso.sweep()
		if len(s.sso.devices) > 10000 {
			s.sso.mu.Unlock()
			problem(w, http.StatusServiceUnavailable, "busy", "too many sign-ins in progress")
			return
		}
		s.sso.devices[handle] = devicePending{deviceCode: da.DeviceCode, interval: iv, expires: exp}
		s.sso.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"handle": handle, "user_code": da.UserCode, "verification_uri": da.VerificationURI,
			"verification_uri_complete": da.VerificationURIComplete, "interval": int(iv.Seconds()), "expire_time": exp.UTC()})
	})
	mux.HandleFunc("POST /v1/auth/device/token", func(w http.ResponseWriter, r *http.Request) {
		if s.sso == nil {
			problem(w, http.StatusNotFound, "not found", "single sign-on is not configured on this hub")
			return
		}
		var body struct {
			Handle string `json:"handle"`
		}
		if !decode(w, r, &body) {
			return
		}
		s.sso.mu.Lock()
		d, ok := s.sso.devices[body.Handle]
		if ok && time.Now().Before(d.nextPoll) { // the hub polls the provider at most once per interval
			s.sso.mu.Unlock()
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
			return
		}
		if ok {
			d.nextPoll = time.Now().Add(d.interval)
			s.sso.devices[body.Handle] = d
		}
		s.sso.mu.Unlock()
		if !ok || time.Now().After(d.expires) {
			problem(w, http.StatusGone, "expired", "this sign-in request expired; run the login command again")
			return
		}
		p, err := s.sso.prov(r.Context())
		if err != nil {
			problem(w, http.StatusBadGateway, "identity provider unavailable", err.Error())
			return
		}
		form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {d.deviceCode}, "client_id": {s.sso.cfg.ClientID}}
		if s.sso.cfg.ClientSecret != "" {
			form.Set("client_secret", s.sso.cfg.ClientSecret)
		}
		resp, err := s.http.PostForm(p.Endpoint().TokenURL, form)
		if err != nil {
			problem(w, http.StatusBadGateway, "identity provider unavailable", err.Error())
			return
		}
		defer resp.Body.Close()
		var tr struct {
			IDToken string `json:"id_token"`
			Error   string `json:"error"`
			Desc    string `json:"error_description"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr)
		switch tr.Error {
		case "":
		case "authorization_pending":
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
			return
		case "slow_down":
			s.sso.mu.Lock()
			d.interval += 5 * time.Second
			d.nextPoll = time.Now().Add(d.interval)
			s.sso.devices[body.Handle] = d
			s.sso.mu.Unlock()
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
			return
		default:
			s.sso.mu.Lock()
			delete(s.sso.devices, body.Handle)
			s.sso.mu.Unlock()
			problem(w, http.StatusForbidden, "sign-in failed", strings.TrimSpace(tr.Error+": "+tr.Desc))
			return
		}
		s.sso.mu.Lock()
		delete(s.sso.devices, body.Handle)
		s.sso.mu.Unlock()
		idt, claims, err := s.sso.verify(r.Context(), tr.IDToken)
		if err != nil {
			problem(w, http.StatusUnauthorized, "invalid ID token", err.Error())
			return
		}
		u, err := s.ssoUser(idt.Issuer, idt.Subject, claims)
		if err != nil {
			problem(w, http.StatusForbidden, "forbidden", err.Error())
			return
		}
		key, err := s.newSession(u.ID, "cli")
		if err != nil {
			storeErr(w, err, "session")
			return
		}
		out := s.userAPI(u)
		out.APIKey = key
		writeJSON(w, http.StatusOK, out)
	})
}

func ssoErrorPage(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Sign-in failed</title><body style="font:15px system-ui;max-width:520px;margin:80px auto"><h1>Sign-in failed</h1><p>%s</p><p><a href="/">Back to the dashboard</a></p>`, html.EscapeString(msg))
}
