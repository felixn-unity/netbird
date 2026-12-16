# Okta SCIM provisioning (fork-only design)

Status: draft for review. Fork-only: upstream ships Okta SCIM as a closed,
cloud-only feature (`x-cloud-only` in `shared/management/http/api/openapi.yml`),
so this is built inside `management/` and never proposed upstream.

## Goal

Okta is the OIDC login provider. Okta SCIM provisions NetBird users and pushes
Okta groups, so group membership, and with it peer group membership and access
policy, follows Okta without manual edits in the dashboard.

Out of scope: password sync, Okta as group *importer* from NetBird, multiple
accounts per token, the cloud `/api/integrations/okta-scim-idp` management API.

## Decisions

| Topic | Decision |
| --- | --- |
| Scope | Fork-only |
| Login | Okta as an identity provider of the embedded Dex (upstream's managed setup); one custom Okta OIDC Web app that also carries SCIM |
| User identity | NetBird `users.id` = `EncodeDexUserID(externalId, connectorID)`, where `externalId` is the Okta user ID Okta sends |
| Auth | Dedicated SCIM bearer token, valid only on `/api/scim/v2/*`, bound to one account |
| Token storage | SHA-256 hash in management config; no database migration |
| User removal | `active=false` blocks the user; Okta never sends `DELETE /Users` |
| Schema changes | None |

## How NetBird stores users and groups

- `users.id` is the JWT `sub` (`management/server/types/user.go:83`). A user
  created under any other ID becomes a duplicate on first login.
- With the embedded Dex, that `sub` is `EncodeDexUserID(upstreamID,
  connectorID)` (`idp/dex/provider.go:597`). The Okta connector keeps Dex's
  default `userIDKey` (`sub`), so `upstreamID` is the Okta user ID, and
  `connectorID` is `okta-<xid>`, generated when Okta is added in the dashboard
  (`management/server/identity_provider.go:286`).
- Group membership lives on the user: `users.auto_groups` is a JSON list of group
  IDs. Groups hold peer membership only (`group_peers`). A SCIM group's `members`
  is therefore derived from, and written to, users' `AutoGroups`.
- `users.email` and `users.name` are AES-GCM encrypted with a random nonce, so
  lookups by email are in-memory scans of the account's decrypted users.
- `users.issued`, `groups.issued` and the embedded `IntegrationReference`
  already exist for sync integrations.

## Architecture

```text
Okta ──HTTPS, Authorization: Bearer nbscim_…──▶ /api/scim/v2/*
   bypass of the normal auth middleware
   └─ scim.AuthMiddleware: constant-time hash compare → (accountID, initiator)
        └─ scim handlers (Users, Groups, discovery)
             └─ scim.Manager ── account.Manager (SaveOrAddUsers, CreateGroups,
                                 UpdateGroups, DeleteGroup) + store reads
```

- `management/server/scim/`: manager with the mapping and business rules.
- `management/server/http/handlers/scim/`: HTTP handlers, SCIM JSON types,
  SCIM error responses.
- Routes are registered in `management/server/http/handler.go`. The bypass list
  uses `path.Match`, where `*` does not cross `/`, so it needs
  `/api/scim/v2/*` and `/api/scim/v2/*/*`.
- All writes go through the existing account manager so events, peer
  propagation, peer expiry and network map updates behave exactly as for
  dashboard edits.

## Authentication

Environment variables on the management (or combined) server:

| Variable | Meaning |
| --- | --- |
| `NB_SCIM_TOKEN_SHA256` | Hex SHA-256 of the bearer token. SCIM is off when unset; a malformed value stops the server. |
| `NB_SCIM_ACCOUNT_ID` | Optional. Without it the installation must have exactly one account. |
| `NB_SCIM_CONNECTOR_ID` | Optional. Without it the account must have exactly one Okta identity provider. |

- The token is `nbscim_` plus 32 random bytes in hex. Only its hash reaches the
  server. `dev/okta-local/up.sh` generates it into the gitignored `.env`.
- Requests compare `sha256(token)` with `subtle.ConstantTimeCompare`.
- Failed attempts share a rate limit (5/s, burst 20) and then get 429.
- Fail closed: no token, a wrong token, or another scheme get 401. A missing
  account or connector gets 503 for every request.
- SCIM acts as an admin service user named "Okta SCIM", created on first use and
  not deletable. It attributes activity events and satisfies the rule that only
  an admin service user may delete integration groups (`validateDeleteGroup`).
- The token never reaches logs.

## Field mapping

### Users

| SCIM | NetBird |
| --- | --- |
| `id` (returned) | `users.id` = `EncodeDexUserID(externalId, ConnectorID)` |
| `externalId` | input to `users.id` (required on create, immutable), returned unchanged |
| `userName` | `users.email` (Okta username format must be email) |
| `emails[primary]` | `users.email` if `userName` is not an email |
| `name.givenName` + `name.familyName`, or `displayName` | `users.name` |
| `active` | `!users.blocked` |
| `groups` (read-only) | derived from `auto_groups`, SCIM groups only |
| — | `issued=integration`, `integration_ref={1, "okta-scim"}`, `role=user`, `pending_approval=false` |

### Groups

| SCIM | NetBird |
| --- | --- |
| `id` | `groups.id`, generated server-side (xid) |
| `displayName` | `groups.name` |
| `members[].value` | user IDs; written as that group's ID in each user's `auto_groups` |
| — | `issued=integration`, `integration_ref={1, "okta-scim"}` |

## Behaviour

### Users

- `GET /Users?filter=userName eq "x"`: case-insensitive match on email over the
  account's non-service users. Returns a list (empty list, not 404, on no match).
  This also lets Okta link users who logged in before SCIM was enabled.
- `GET /Users`: paginated with `startIndex`/`count`, stable order by `id`,
  integer `totalResults`/`startIndex`/`itemsPerPage`.
- `POST /Users`:
  - `externalId` missing, empty, or not of the form `00u` + alphanumerics:
    400. The server never invents a user ID.
  - The SCIM `id` is the Okta user ID itself. NetBird IDs are standard base64
    and can contain `/`, which would break `/Users/{id}`.
  - ID already exists in this account: 409 (`uniqueness`).
  - ID exists in another account: 409, with no detail about the other account.
  - Otherwise create through `SaveOrAddUsers(addIfNotExists=true)`.
  - `ConnectorID` must name an existing Okta connector of the account at
    startup, or SCIM refuses to start (fail closed).
- `PUT /Users/{id}`: full replace of name, email, `active`. This is the main
  update path: custom (App Integration Wizard) apps send *all* updates,
  including deactivate, as PUT.
- `PATCH /Users/{id}`: `replace` on `active`, `userName`, `name.*`, `emails`,
  with or without `path`.
- `active=false` blocks the user, which expires and disconnects their peers.
  `active=true` unblocks.
- `DELETE /Users/{id}`: blocks, never deletes. Deleting would remove the user's
  peers and could call back into Okta through the IdP manager.
- Owners and service users are never modified through SCIM (403).

### Groups

- Only groups with `issued=integration` and the `okta-scim` reference are visible
  or writable through SCIM. Dashboard and JWT groups are never touched.
- `GET /Groups?filter=displayName eq "x"`: exact match among SCIM groups.
- `POST /Groups`: 409 if any group in the account already has that name, so a
  pushed Okta group can never silently merge with a dashboard group used in
  policies.
- `PUT /Groups/{id}`: rename plus full replacement of `members`. The diff is
  applied as one `SaveOrAddUsers` call over the affected users.
- `PATCH /Groups/{id}`: `replace` displayName; `add` members; `remove` with
  `members[value eq "id"]`; `replace` members.
- Unknown member IDs: 400 with the offending IDs, no partial write.
- `DELETE /Groups/{id}`: check first that nothing other than users references
  the group (policies, routes, setup keys, DNS, …). If something does, 409 and no
  change. Otherwise remove it from users' `auto_groups`, then delete it.
  Responses: 204 on success.
- Write responses may omit `members` (Okta does not need them back); GET
  returns the derived list.

### Errors and discovery

- Error body: `{"schemas": ["urn:ietf:params:scim:api:messages:2.0:Error"],
  "status": "409", "scimType": "uniqueness", "detail": "..."}`, `status` as a
  string. Content type `application/scim+json`.
- Static `/ServiceProviderConfig`, `/ResourceTypes`, `/Schemas`: patch yes,
  filter yes (max 100), bulk/sort/etag/changePassword no, auth scheme
  `oauthbearertoken`.

## Required account settings

- `GroupsPropagationEnabled` on, or membership changes do not move peers. SCIM
  logs a warning at startup when it is off.
- JWT group sync off for the account. It only manages `issued=jwt` groups, so it
  cannot overwrite SCIM groups, but running both makes group origin confusing.

## Okta setup

The official Okta catalog "NetBird" app cannot be used: its SCIM base URL is
hardcoded to NetBird's cloud. Instead, one custom app does both login and SCIM:

1. Create App Integration > OIDC > Web Application (Authorization Code), with
   sign-in redirect `https://<netbird>/oauth2/callback`. Add it in NetBird as an
   Okta identity provider; note the connector ID for `ConnectorID`.
2. General > Provisioning: SCIM. Base URL `https://<netbird>/api/scim/v2`,
   unique identifier `userName`, auth "HTTP Header" with `Bearer <token>`.
3. To App: enable Create Users, Update User Attributes, Deactivate Users.
   Push Groups for the groups NetBird should see.
4. Application username format: Email.
5. Before rollout, provision one test user who has never logged in, then log in
   as them. NetBird must show one user, not two. A duplicate means `externalId`
   is not the Okta user ID: map it in the app's attribute mappings and repeat.
   Do not roll out until it matches.

## Concurrency

- SCIM writes are serialized by a mutex in the SCIM service, so concurrent Okta
  requests cannot interleave read-modify-write on users' auto groups.
- Known limitation: that mutex does not cover dashboard edits. A SCIM write that
  races a dashboard edit of the same user can overwrite it, as two concurrent
  dashboard edits already can.
- Group delete is attempted first. Only when user membership is the last link is
  membership stripped and the delete retried; if the retry is refused,
  membership is restored.

## Testing

- Unit tests against the real SQLite test store (no mocks for our own code),
  using Okta's documented payloads as fixtures: create, filter, PUT deactivate,
  PATCH deactivate, group push, member add, remove and replace, group rename,
  group delete success and 409.
- Assert end state: the stored user row, `auto_groups`, peers in `group_peers`
  after propagation, peers expired after `active=false`.
- Auth: wrong token, no token, disabled config, malformed hash all 401; a valid
  token cannot reach any non-SCIM route.
- `go test -race` on the touched packages.

## Delivery

Three PRs inside the fork, each building and testing on its own:

1. Config, token helper, SCIM auth middleware, discovery endpoints.
2. Users endpoints.
3. Groups endpoints and membership.

## Open questions

- Whether Okta sends the Okta user ID in `externalId` by default for a custom
  app; settled by the test-user step above.
- Whether `members` pushed for users not yet assigned to the app occurs in
  practice; the 400 behaviour can be relaxed to skip with a warning if it does.
- Approving a pending user through SCIM sends no network map update of its own,
  as with dashboard approval.
- Once SCIM owns a user or group (`issued=integration`), only an admin service
  user can delete it, not the owner in the dashboard.
