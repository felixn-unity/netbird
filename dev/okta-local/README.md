# Local NetBird stack with Okta login

A lab stack for developing the fork against an Okta sandbox tenant. Management
is built from this checkout; signal, relay and dashboard use the stock images.
Okta is the OIDC provider directly (no embedded Dex), so a user's NetBird ID is
their Okta user ID (`00u…`), which the SCIM design relies on.

| Service    | URL                      |
| ---------- | ------------------------ |
| Dashboard  | http://localhost:8080    |
| Management | http://localhost:33073   |
| Signal     | localhost:10000          |
| Relay      | rel://localhost:33080    |

## 1. Okta sandbox setup

Everything uses the **org authorization server** (`https://<org>.okta.com`), not
`/oauth2/default`, so the ID token `sub` is the Okta user ID.

**Dashboard app**: Applications > Create App Integration > OIDC > Single-Page
Application.

- Grant types: Authorization Code, Refresh Token.
- Sign-in redirect URIs: `http://localhost:8080/nb-auth`,
  `http://localhost:8080/nb-silent-auth`.
- Sign-out redirect URI: `http://localhost:8080/`.
- Assignments: the test users or a test group.
- Copy the Client ID to `OKTA_SPA_CLIENT_ID`.

**CLI app**: Create App Integration > OIDC > Native Application.

- Grant types: Authorization Code, Refresh Token, Device Authorization.
- Sign-in redirect URI: `http://localhost:53000`.
- Client authentication: none (PKCE).
- Same assignments. Copy the Client ID to `OKTA_CLI_CLIENT_ID`.

**CORS**: Security > API > Trusted Origins > add `http://localhost:8080` with
CORS enabled, so the dashboard can call Okta from the browser.

## 2. Start

```bash
cd dev/okta-local
./up.sh            # first run creates .env from .env.example and stops
$EDITOR .env       # OKTA_ORG_URL, OKTA_SPA_CLIENT_ID, OKTA_CLI_CLIENT_ID
./up.sh            # generates secrets, renders management.json, builds, starts
```

Open http://localhost:8080 and sign in with an Okta test user. The first user
becomes the account owner.

After changing management code, rebuild and restart just that service:

```bash
./up.sh management
docker compose logs -f management
```

## 3. Stop

```bash
./down.sh          # keeps data/
./down.sh --wipe   # also deletes the store, for a fresh account
```

## Connecting a peer

`netbird up` rewrites routing, firewall and DNS, so do not run it on your
workstation. Use a throwaway VM or container and point it at
`http://<host ip>:33073`. The signal and relay addresses handed to peers are
`localhost`, so they only work for a client on this host until they are changed
to an address the peer can reach.

## SCIM (later)

Okta's SCIM client runs in Okta's cloud and cannot reach `localhost`. Testing
SCIM from Okta needs a public HTTPS URL for management, for example a tunnel
(cloudflared, ngrok) to port 33073. Until then, SCIM is tested locally with
Okta's documented request payloads.

## Files

- `docker-compose.yml`: the stack.
- `management.json.tmpl`: management config, rendered to `management.json` by
  `up.sh` (gitignored).
- `.env.example`: settings; copy to `.env` (gitignored).
- `data/`: management store (gitignored).
