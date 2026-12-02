# Single sign-on (Zitadel and other OIDC providers)

A hub can let people sign in with an OpenID Connect identity provider instead of pasting API keys. This guide uses [Zitadel](https://zitadel.com), but Keycloak, Authentik, Authelia, Okta, Entra ID and Google work the same way.

Once SSO is on:

| Where | How you sign in |
|---|---|
| Dashboard | **Sign in with Zitadel** button: the browser goes to Zitadel and back, using the authorization code flow with PKCE |
| CLI | `ogm login https://hub.example.com --sso` prints a link and a code. You approve it in any browser, even on your phone (device flow) |
| Scripts, CI, service accounts | send a Zitadel-issued JWT as `Authorization: Bearer …` |

API keys, scoped keys, invites and instance identity keep working alongside SSO.

## How users and roles map

- The first sign-in creates the ogm user, with starter credits, a personal project and membership of `default`. The name comes from `preferred_username` or `email`, for example `alice@example.com` becomes `alice`. If that name is taken, the user gets `alice-2`.
- Identities are keyed by the provider's issuer and subject, never by name or email. A Zitadel account named `admin` cannot take over the hub's existing `admin` user; it becomes `admin-2`.
- `--oidc-required-role ogm-user`: users without this role are refused, and no account is created for them. Set it if your Zitadel instance allows self-registration, or anyone who can register can join your cluster.
- `--oidc-admin-role ogm-admin`: holding this role makes the user a cluster admin. Losing it demotes them to member at their next sign-in or token use. Without this flag, roles are managed in ogm (`PATCH /v1/users/{name}`).
- Roles are read from Zitadel's `urn:zitadel:iam:org:project:roles` claims, or from `roles` and `groups` for other providers. `--oidc-roles-claim` picks a different claim.
- Dashboard and CLI sign-ins get an ogm session key (`ogms_…`) valid for `--oidc-session-ttl` (default 7 days). **Log out** revokes it. Deactivating someone in Zitadel blocks new sign-ins at once, but existing sessions run until they expire. To cut someone off immediately, delete or demote them in ogm.

## Set up Zitadel

1. **Create a project** named, for example, `ogm`. In its settings, turn on **Assert Roles on Authentication**.
2. **Add roles** `ogm-user` and `ogm-admin`.
3. **Create an application** in the project:
   - **Type:** Native (or User Agent)
   - **Authentication method:** PKCE (`NONE`)
   - **Redirect URI:** `https://hub.example.com/auth/callback`, using your hub's `--public-url`
   - **Grant types:** Authorization Code and Device Code
   - **Token settings:** turn on **User roles inside ID token** and **User Info inside ID Token**. Set **Auth token type** to JWT if scripts will use access tokens.

   Note the **Client ID**.
4. **Grant users** the `ogm-user` role, and give admins `ogm-admin` too, under the project's **Authorizations**.
5. **Start the hub:**

```sh
ogm server --public-url https://hub.example.com \
  --oidc-issuer https://auth.example.com \
  --oidc-client-id 312345678901234567 \
  --oidc-name Zitadel \
  --oidc-required-role ogm-user \
  --oidc-admin-role ogm-admin \
  --oidc-audiences 312345678901234560      # the Zitadel project ID, for service-account tokens
```

Every flag also has an environment variable: `OGM_OIDC_ISSUER`, `OGM_OIDC_CLIENT_ID`, `OGM_OIDC_CLIENT_SECRET`, `OGM_OIDC_SCOPES`, `OGM_OIDC_AUDIENCES`, `OGM_OIDC_ROLES_CLAIM`, `OGM_OIDC_ADMIN_ROLE`, `OGM_OIDC_REQUIRED_ROLE` and `OGM_OIDC_NAME`. A client secret is optional, because PKCE is always used.

The hub starts even while Zitadel is unreachable. It discovers the provider on first use and retries every 10 seconds.

## Service accounts and CI

Create a Zitadel **service user** with **Access Token Type: JWT** and grant it `ogm-user`. Then use the client-credentials grant:

```sh
TOKEN=$(curl -s -u "$CLIENT_ID:$CLIENT_SECRET" https://auth.example.com/oauth/v2/token \
  -d grant_type=client_credentials \
  -d "scope=openid profile urn:zitadel:iam:org:project:id:$ZITADEL_PROJECT_ID:aud urn:zitadel:iam:org:projects:roles" | jq -r .access_token)
curl -H "Authorization: Bearer $TOKEN" https://hub.example.com/v1/me
```

- **`profile`** lets the hub name the account after the service user (otherwise it is named after its numeric ID).
- **The `:aud` scope** puts the project ID in the token's audience, which the hub accepts because of `--oidc-audiences`.
- **Permissions:** the token acts as that user, with full access to everything the user can reach. For a narrower credential, sign in once and create a [scoped API key](services.md#scoped-api-keys).

## Security notes

- The hub verifies every token's signature against the provider's published keys (JWKS), plus its issuer, expiry and audience. Browser sign-ins also check the nonce and PKCE verifier, and a cookie binds each sign-in to the browser that started it, so nobody can sign you in as them.
- The dashboard receives its session key in the URL fragment (`/#sso=…`), which browsers never send to servers. The dashboard removes it from the address bar immediately.
- Zitadel itself is a separate service with its own database, so the hub does not embed it. Zitadel v3 and later are AGPL-3.0. The hub only talks to it over standard OIDC, so ogm's license is unaffected.
