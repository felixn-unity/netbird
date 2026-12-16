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
| Login | Okta OIDC directly; the login `sub` is the Okta user ID (`00u…`) |
| User identity | NetBird `users.id` = SCIM `externalId` sent by Okta, which must be the Okta user ID |
| Auth | Dedicated SCIM bearer token, valid only on `/api/scim/v2/*`, bound to one account |
| Token storage | SHA-256 hash in management config; no database migration |
| User removal | `active=false` blocks the user; Okta never sends `DELETE /Users` |
| Schema changes | None |

## How NetBird stores users and groups

- `users.id` is the JWT `sub` (`management/server/types/user.go:83`). A user
  created under any other ID becomes a duplicate on first login.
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

Config (management.json), for example:

```json
"Scim": {
  "Enabled": true,
  "AccountID": "<account id>",
  "InitiatorUserID": "<admin service user id>",
  "TokenSHA256": "<hex sha256 of the token>"
}
```

- The token is generated once (`nbscim_` + 32 random bytes, base62) by a small
  CLI helper, which prints the token and its hash. Only the hash is stored.
- Requests compare `sha256(token)` with `subtle.ConstantTimeCompare`.
- Fail closed: SCIM disabled, missing or malformed config, unknown account,
  missing initiator, or a bad token all return 401, and the routes are not
  registered at all when `Enabled` is false.
- `InitiatorUserID` is an admin service user created once in the dashboard.
  It attributes activity events to "SCIM" and satisfies existing rules that only
  a service user may delete integration groups (`group.go`, `validateDeleteGroup`).
- The token never reaches logs. Failed attempts log at warn without the token.
- Requests are rate limited the same way PAT authentication is.

## Field mapping

### Users

| SCIM | NetBird |
| --- | --- |
| `id` (returned) | `users.id` = `externalId` |
| `externalId` | `users.id` (required on create, immutable) |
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
  - ID already exists in this account: 409 (`uniqueness`).
  - ID exists in another account: 409, with no detail about the other account.
  - Otherwise create through `SaveOrAddUsers(addIfNotExists=true)`.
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

1. Create an app integration: SCIM 2.0, App Integration Wizard.
2. Base URL `https://<management>/api/scim/v2`, unique identifier `userName`,
   auth "HTTP Header" with `Bearer <token>`.
3. Enable Create Users, Update User Attributes, Deactivate Users, Push Groups.
4. Username format: Email.
5. Before rollout, provision one test user and confirm the `externalId` NetBird
   received (visible as the user ID in the dashboard) equals the user's Okta ID
   in the Okta admin console. If it does not, map `externalId` to the Okta user
   ID in the app's attribute mappings and repeat. Do not roll out until it
   matches.

## Concurrency

- Group membership writes touch many users, so each SCIM write runs under the
  account write lock, the same way the users handler calls `SaveOrAddUsers`.
- Group delete runs its reference check and its writes inside one store
  transaction, so a concurrent policy edit cannot slip in between.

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

- Whether Okta sends the Okta user ID in `externalId` by default for this app;
  settled by the test-user step above.
- Whether `members` pushed for users not yet assigned to the app occurs in
  practice; the 400 behaviour can be relaxed to skip with a warning if it does.
