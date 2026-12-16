# Local NetBird stack with Okta login

A lab stack for developing the fork against an Okta sandbox tenant:

- `netbird-server`: the combined server (management, signal, relay, STUN and the
  embedded Dex IdP), built from this checkout.
- `dashboard`: the stock dashboard image.
- `caddy`: puts both on one origin, http://localhost:8091, the same way
  upstream's getting-started setup does with Traefik.

Okta is added inside NetBird as an identity provider (a Dex connector), as in
upstream's [Okta guide](https://docs.netbird.io/selfhosted/identity-providers/managed/okta).
The official Okta catalog "NetBird" app cannot be used: its SCIM endpoint is
hardcoded to NetBird's cloud.

## 1. Start

```bash
cd dev/okta-local
./up.sh
```

Open http://localhost:8091. On first start NetBird asks you to create the owner
account (a local user). Keep it: it is the break-glass login when Okta is down.

## 2. Okta sandbox: one custom app

Applications > Create App Integration > **OIDC - OpenID Connect** > **Web
Application**.

- App integration name: `NetBird local`.
- Grant type: Authorization Code.
- Sign-in redirect URI: `http://localhost:8091/oauth2/callback` (NetBird also
  shows it when you add the provider).
- Sign-out redirect URI: `http://localhost:8091/`.
- Assignments: limit to a test group with two or three test users.
- Save, then copy the Client ID and Client Secret.

SCIM provisioning is added to this same app later, once the SCIM endpoint exists
(see the design in `docs/scim/okta-scim-design.md`).

## 3. Add Okta in NetBird

Log in as the owner, then Settings > Identity Providers > Add Identity Provider:

- Type: Okta
- Name: Okta
- Client ID / Client Secret: from the Okta app
- Issuer: your org URL, for example `https://dev-123456.okta.com`
  (not `/oauth2/default`)

Log out and sign in with "Okta" as a test user. With user approval enabled, the
owner approves the user under Team > Users.

## 4. Day to day

```bash
./up.sh netbird-server                      # rebuild and restart after code changes
docker compose logs -f netbird-server
./down.sh                                   # stop, keep data/
./down.sh --wipe                            # stop and delete data/ for a fresh account
```

## Connecting a peer

`netbird up` rewrites routing, firewall and DNS, so do not run it on your
workstation. Use a throwaway VM or container. The addresses handed to peers are
`localhost:8091`, so they only work for a client on this host until
`exposedAddress` is changed to an address the peer can reach.

## SCIM from Okta (later)

Okta's SCIM client runs in Okta's cloud and cannot reach `localhost`. Testing
SCIM from Okta needs a public HTTPS URL for this stack, such as a tunnel to port
8091. Until then, SCIM is tested locally with Okta's documented payloads.

## Files

- `docker-compose.yml`, `Caddyfile`: the stack.
- `config.yaml.tmpl`: combined server config, rendered to `config.yaml` by
  `up.sh` (gitignored).
- `.env.example`: ports and secrets; `up.sh` copies it to `.env` and generates
  the secrets (gitignored).
- `data/`: store and IdP database (gitignored).
