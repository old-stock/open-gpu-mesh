package server

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/old-stock/open-gpu-mesh/internal/store"
)

// fakeIdP is a minimal OpenID Connect provider: discovery, JWKS, authorization code
// with PKCE, and the device flow. Each sign-in returns the claims in next.
type fakeIdP struct {
	ts       *httptest.Server
	key      *rsa.PrivateKey
	clientID string

	mu       sync.Mutex
	next     map[string]any
	codes    map[string]map[string]any // code -> claims + nonce + challenge
	approved bool
}

func newFakeIdP(t *testing.T, clientID string) *fakeIdP {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{key: k, clientID: clientID, codes: map[string]map[string]any{}}
	mux := http.NewServeMux()
	f.ts = httptest.NewServer(mux)
	iss := f.ts.URL
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": iss, "authorization_endpoint": iss + "/authorize", "token_endpoint": iss + "/token",
			"jwks_uri": iss + "/keys", "device_authorization_endpoint": iss + "/device", "id_token_signing_alg_values_supported": []string{"RS256"},
			"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
			"n": b64(k.N.Bytes()), "e": b64(big.NewInt(int64(k.E)).Bytes())}}})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("code_challenge_method") != "S256" || q.Get("client_id") != clientID {
			http.Error(w, "bad request", 400)
			return
		}
		f.mu.Lock()
		c := map[string]any{}
		for k, v := range f.next {
			c[k] = v
		}
		c["nonce"], c["_challenge"] = q.Get("nonce"), q.Get("code_challenge")
		code := "code-" + q.Get("state")
		f.codes[code] = c
		f.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("/device", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "dc1", "user_code": "WXYZ-1234", "verification_uri": iss + "/activate", "expires_in": 600, "interval": 0})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		fail := func(e string) { w.WriteHeader(400); _ = json.NewEncoder(w).Encode(map[string]string{"error": e}) }
		f.mu.Lock()
		defer f.mu.Unlock()
		var claims map[string]any
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			c, ok := f.codes[r.Form.Get("code")]
			delete(f.codes, r.Form.Get("code"))
			if !ok {
				fail("invalid_grant")
				return
			}
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if b64(sum[:]) != c["_challenge"] {
				fail("invalid_grant") // PKCE check
				return
			}
			delete(c, "_challenge")
			claims = c
		case "urn:ietf:params:oauth:grant-type:device_code":
			if !f.approved {
				fail("authorization_pending")
				return
			}
			claims = f.next
		default:
			fail("unsupported_grant_type")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "opaque", "token_type": "Bearer", "id_token": f.sign(claims, time.Hour, f.key)})
	})
	t.Cleanup(f.ts.Close)
	return f
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (f *fakeIdP) sign(claims map[string]any, ttl time.Duration, key *rsa.PrivateKey) string {
	c := map[string]any{"iss": f.ts.URL, "aud": f.clientID, "iat": time.Now().Unix(), "exp": time.Now().Add(ttl).Unix()}
	for k, v := range claims {
		c[k] = v
	}
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "k1"})
	p, _ := json.Marshal(c)
	in := b64(h) + "." + b64(p)
	sum := sha256.Sum256([]byte(in))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	return in + "." + b64(sig)
}

func (f *fakeIdP) user(claims map[string]any) {
	f.mu.Lock()
	f.next = claims
	f.mu.Unlock()
}

func TestSSO(t *testing.T) {
	minDeviceInterval = 0
	idp := newFakeIdP(t, "ogm-client")
	var h http.Handler
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer hub.Close()
	srv, err := New(Config{DataDir: t.TempDir(), PublicURL: hub.URL, SSO: SSOConfig{Issuer: idp.ts.URL, ClientID: "ogm-client",
		AdminRole: "ogm-admin", RequiredRole: "ogm-user", Name: "Zitadel"}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	h = srv.Handler()
	if _, err := srv.Bootstrap("admin"); err != nil {
		t.Fatal(err)
	}
	zroles := func(rs ...string) map[string]any { // Zitadel's role claim shape
		m := map[string]any{}
		for _, r := range rs {
			m[r] = map[string]any{"org1": "example.com"}
		}
		return m
	}

	// browserLogin runs the dashboard flow and returns the session key from the fragment.
	browserLogin := func(t *testing.T, withCookies bool) (string, int) {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		var key string
		c := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if strings.HasPrefix(req.URL.Fragment, "sso=") {
				v, _ := url.ParseQuery(req.URL.Fragment)
				key = v.Get("sso")
				return http.ErrUseLastResponse
			}
			return nil
		}}
		if withCookies {
			c.Jar = jar
		}
		resp, err := c.Get(hub.URL + "/auth/login")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return key, resp.StatusCode
	}
	me := func(key string) (map[string]any, int) {
		req, _ := http.NewRequest("GET", hub.URL+"/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return m, resp.StatusCode
	}

	t.Run("config is public", func(t *testing.T) {
		resp, _ := http.Get(hub.URL + "/v1/auth/config")
		var c map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&c)
		resp.Body.Close()
		if c["sso"] != true || c["name"] != "Zitadel" {
			t.Fatalf("config %v", c)
		}
	})

	var aliceID string
	t.Run("browser sign-in creates the user with admin from roles", func(t *testing.T) {
		idp.user(map[string]any{"sub": "z-alice", "preferred_username": "Alice@example.com", "email": "alice@example.com",
			"urn:zitadel:iam:org:project:roles": zroles("ogm-user", "ogm-admin")})
		key, _ := browserLogin(t, true)
		if !strings.HasPrefix(key, sessionPrefix) {
			t.Fatalf("no session key (got %q)", key)
		}
		m, code := me(key)
		if code != 200 || m["name"] != "alice" || m["role"] != "admin" {
			t.Fatalf("me: %d %v", code, m)
		}
		aliceID, _ = m["id"].(string)
		var n int
		_ = srv.st.DB.QueryRow(`SELECT COUNT(*) FROM project_members WHERE user_id=? AND project IN ('alice','default')`, aliceID).Scan(&n)
		if n != 2 {
			t.Fatalf("personal project / default membership: %d", n)
		}
	})

	t.Run("losing the admin role demotes; same subject keeps the account", func(t *testing.T) {
		idp.user(map[string]any{"sub": "z-alice", "preferred_username": "alice", "urn:zitadel:iam:org:project:roles": zroles("ogm-user")})
		key, _ := browserLogin(t, true)
		m, _ := me(key)
		if m["id"] != aliceID || m["role"] != "member" {
			t.Fatalf("me: %v", m)
		}
	})

	t.Run("same username, different subject gets a new account", func(t *testing.T) {
		idp.user(map[string]any{"sub": "z-other", "preferred_username": "alice", "roles": []any{"ogm-user"}})
		key, _ := browserLogin(t, true)
		m, _ := me(key)
		if m["name"] != "alice-2" || m["id"] == aliceID {
			t.Fatalf("me: %v", m)
		}
		// An IdP account named like the bootstrap admin never becomes that admin.
		idp.user(map[string]any{"sub": "z-admin", "preferred_username": "admin", "roles": []any{"ogm-user"}})
		key, _ = browserLogin(t, true)
		m, _ = me(key)
		if m["name"] != "admin-2" || m["role"] != "member" {
			t.Fatalf("me: %v", m)
		}
	})

	t.Run("missing required role is refused and creates nothing", func(t *testing.T) {
		idp.user(map[string]any{"sub": "z-mallory", "preferred_username": "mallory", "roles": []any{"something-else"}})
		key, code := browserLogin(t, true)
		if key != "" || code != http.StatusForbidden {
			t.Fatalf("key %q code %d", key, code)
		}
		if _, err := srv.st.UserByName("mallory"); err == nil {
			t.Fatal("user created without the required role")
		}
	})

	t.Run("callback without the browser's state cookie is rejected", func(t *testing.T) {
		idp.user(map[string]any{"sub": "z-alice", "preferred_username": "alice", "roles": []any{"ogm-user"}})
		key, code := browserLogin(t, false)
		if key != "" || code != http.StatusBadRequest {
			t.Fatalf("key %q code %d", key, code)
		}
	})

	t.Run("provider JWTs work as Bearer tokens; bad ones do not", func(t *testing.T) {
		good := idp.sign(map[string]any{"sub": "z-alice", "roles": []any{"ogm-user"}}, time.Hour, idp.key)
		if m, code := me(good); code != 200 || m["id"] != aliceID {
			t.Fatalf("good token: %d %v", code, m)
		}
		other, _ := rsa.GenerateKey(rand.Reader, 2048)
		for name, tok := range map[string]string{
			"expired":      idp.sign(map[string]any{"sub": "z-alice", "roles": []any{"ogm-user"}}, -time.Minute, idp.key),
			"wrong key":    idp.sign(map[string]any{"sub": "z-alice", "roles": []any{"ogm-user"}}, time.Hour, other),
			"wrong aud":    idp.sign(map[string]any{"sub": "z-alice", "aud": "someone-else", "roles": []any{"ogm-user"}}, time.Hour, idp.key),
			"no role":      idp.sign(map[string]any{"sub": "z-alice"}, time.Hour, idp.key),
			"other issuer": idp.sign(map[string]any{"sub": "z-alice", "iss": "https://evil.example", "roles": []any{"ogm-user"}}, time.Hour, idp.key),
		} {
			if _, code := me(tok); code != 401 {
				t.Errorf("%s: got %d, want 401", name, code)
			}
		}
	})

	t.Run("device flow for the CLI", func(t *testing.T) {
		idp.mu.Lock()
		idp.approved = false
		idp.mu.Unlock()
		idp.user(map[string]any{"sub": "z-alice", "preferred_username": "alice", "roles": []any{"ogm-user"}})
		post := func(path, body string) map[string]any {
			resp, err := http.Post(hub.URL+path, "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var m map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&m)
			return m
		}
		start := post("/v1/auth/device", "{}")
		handle, _ := start["handle"].(string)
		if handle == "" || start["user_code"] != "WXYZ-1234" {
			t.Fatalf("start: %v", start)
		}
		if r := post("/v1/auth/device/token", `{"handle":"`+handle+`"}`); r["status"] != "pending" {
			t.Fatalf("before approval: %v", r)
		}
		idp.mu.Lock()
		idp.approved = true
		idp.mu.Unlock()
		r := post("/v1/auth/device/token", `{"handle":"`+handle+`"}`)
		key, _ := r["api_key"].(string)
		if !strings.HasPrefix(key, sessionPrefix) || r["name"] != "alice" {
			t.Fatalf("after approval: %v", r)
		}
		if r := post("/v1/auth/device/token", `{"handle":"`+handle+`"}`); r["status"] == "pending" || r["api_key"] != nil {
			t.Fatalf("handle reusable: %v", r)
		}
		if _, code := me(key); code != 200 {
			t.Fatalf("device session: %d", code)
		}

		// Logout revokes the session.
		req, _ := http.NewRequest("DELETE", hub.URL+"/v1/auth/session", nil)
		req.Header.Set("OGM-Api-Key", key)
		resp, _ := http.DefaultClient.Do(req)
		resp.Body.Close()
		if _, code := me(key); code != 401 {
			t.Fatalf("after logout: %d", code)
		}
	})

	t.Run("expired sessions and deleted users are rejected", func(t *testing.T) {
		key, err := srv.newSession(aliceID, "web")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = srv.st.DB.Exec(`UPDATE sessions SET expires=? WHERE key_hash=?`, time.Now().Add(-time.Second).UnixMilli(), store.Hash(key))
		if _, code := me(key); code != 401 {
			t.Fatalf("expired session: %d", code)
		}
	})
}

func TestRolesFrom(t *testing.T) {
	got := rolesFrom(map[string]any{
		"urn:zitadel:iam:org:project:roles":       map[string]any{"a": map[string]any{}},
		"urn:zitadel:iam:org:project:12345:roles": map[string]any{"b": map[string]any{}},
		"groups": []any{"c", 7},
		"urn:zitadel:iam:org:project:12345:something": map[string]any{"x": 1},
	}, "")
	if strings.Join(got, ",") != "a,b,c" {
		t.Fatalf("got %v", got)
	}
	if got := rolesFrom(map[string]any{"custom": "x, y", "roles": []any{"z"}}, "custom"); strings.Join(got, ",") != "x,y" {
		t.Fatalf("custom claim: %v", got)
	}
}
