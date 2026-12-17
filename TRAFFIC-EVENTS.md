# Traffic events, audit and access logs (fork)

What self-hosted NetBird logs, what this fork adds, and how the logs leave the
platform for Elastic, Sumo Logic or a similar log platform.

## What exists

| Log | Upstream self-hosted | This fork |
| --- | --- | --- |
| Audit events (`/api/events/audit`) | Yes, activity store | Unchanged |
| Reverse-proxy access logs (`/api/events/proxy`) | Yes, with retention | Unchanged |
| Traffic events (`/api/events/network-traffic`) | No, cloud-only | Receiver, local store, API, NDJSON export |
| Event streaming (Datadog, S3, Firehose, generic HTTP) | No, cloud-only | Audit and traffic events, configured in the dashboard |
| NDJSON export | No | Traffic events, for any log shipper that tails files |

Upstream already ships the client side. Every agent can collect flows and
stream them over gRPC (`flow/proto/flow.proto`); only the server side is
missing.

- The client reads kernel conntrack on Linux in kernel mode, or hooks into the
  userspace firewall and forwarder in userspace and netstack mode. It aggregates
  flows over an interval and streams them to the receiver, retrying any event
  that is not acknowledged. Code: `client/internal/netflow/`, `flow/client/`.
- Management carries a per-peer `FlowConfig` in `NetbirdConfig.flow`, with the
  receiver URL, an auth token, the interval and the collection flags.
- In upstream the integrations module leaves all of it inert. It stores no flow
  settings and returns an unchanged config from `ExtendNetBirdConfig`, so peers
  are never told to send anything.

## Architecture

```text
 peers ── gRPC stream FlowService.Events (Bearer token) ──▶ receiver (in management)
   ▲                                                         │ verify token, peer key
   │ FlowConfig {url, token, interval, enabled, ...}         │ enrich with names
   │                                                         ▼ batched write, then ack
 management ◀── settings (dashboard toggle, groups) ── traffic_events DB (local spool)
   │                                                         │
   └── GET /api/events/network-traffic ◀──── query ──────────┤
                                                             ▼ cursor per consumer
          activity store (audit) ──▶ event streaming ──▶ Datadog / S3 / Firehose /
                                                         generic HTTP (Sumo, Elastic)
                                       NDJSON files ──▶ Filebeat / Elastic Agent /
                                                        Sumo collector / Fluent Bit
```

### Management

- **Settings.** The dashboard toggles (enable, packet counters, limit to groups)
  are stored in their own table, `traffic_event_settings`, in the main store.
  The account settings table is untouched. No groups means all peers, matching
  the dashboard text. Changing them pushes new config to the connected peers
  of the account straight away, through the token refresh push: a network-map
  push carries no `NetbirdConfig`, and a partial one would drop the Signal
  token. A peer that joins or leaves a selected group picks the change up at
  its next token refresh or reconnect.
- **Per-peer config.** A fork wrapper around `ExtendNetBirdConfig` adds
  `FlowConfig` at all three places management sends `NetbirdConfig`: sync,
  envelope sync and token refresh. A peer gets `enabled=true` only when the
  feature is configured on the server, the account has it on, and the peer is in
  one of the groups. A misconfigured receiver must not switch collection on,
  because the client keeps unacknowledged events in memory with no limit.
- **Token.** `base64url(payload).base64url(HMAC-SHA256(secret, payload))`, with
  the payload holding the peer ID and expiry. The receiver looks the account up
  from the peer, so a deleted peer's token stops working. The expiry is rounded
  to a day and set seven days out, so the token only changes once a day and a
  network-map update does not reconnect every flow stream.

### Receiver

- Registered on the management gRPC server, so it shares the management port and
  TLS. Path: `/flow.FlowService/Events`.
- Checks the token when the stream opens, sends a response header straight away
  (the client requires one), then reads events.
- Each event's `public_key` must be the key of the peer named in the token,
  otherwise the stream is refused. One peer cannot report flows for another.
- Events go to one batch writer: a single transaction about every 250 ms or every
  1000 events. Acks are sent only after commit, so delivery is at least once.
  Duplicates from client retries are dropped on the unique `event_id`.
- If the account has turned the feature off, or the peer left the selected
  groups, events are acknowledged and dropped.

### Enrichment

Rows are enriched when written, because Elastic and Sumo have no access to the
management database. Per account, a snapshot of peers, users, policies, network
resources and routes is cached for 30 seconds.

- **Overlay IPs** resolve to the peer: name, DNS label, OS, geo location and
  owner.
- **Other IPs** use the resource ID the client attached. That ID is the route ID
  before `:`, which is the network resource ID for resources. It resolves to a
  host, subnet or domain resource, or to a classic route.
- **Rule ID** resolves to the policy name. Clients send the policy's public ID
  from the network map; it is stored as the internal ID so the dashboard can
  link it. Resources and routes resolve by either ID too. Only inbound rows
  carry a rule ID, because the client checks ACLs on inbound traffic.
- **User** is the owner of the source peer, falling back to the destination
  peer.
- **Connection type** is `ROUTED` when either side is a resource or route, and
  `P2P` otherwise.

### Local store

- **Engine.** Follows the main store unless set: SQLite uses its own file
  (`traffic_events.db` in the data directory), Postgres reuses the main DSN.
  Same pattern as the proxy access log store. It is kept out of the
  main store: SQLite allows one writer, and flow volume should not slow down
  management.
- **Columns.** One row per reported event, denormalized: IDs plus the names
  resolved at write time, so a query needs no joins.
- **Indexes.** `(account_id, window_start)` for time-bounded queries,
  `seq` for the NDJSON export, `(account_id, seq)` for event streaming, plus
  the filter columns.
- **Order.** One writer goroutine commits in order, so `seq` grows in
  commit order and an exporter cursor never skips a row. This holds because
  management runs one active instance.

### Retention

The local store is a bounded buffer, not an archive. Event streaming forwards
from it, and whatever is not shipped before it falls out of the buffer is lost.
With no streaming integration it simply holds the last day of traffic for the
dashboard.

| Setting | Default | Effect |
| --- | --- | --- |
| `NB_TRAFFIC_EVENTS_RETENTION` | `24h` | Rows older than this are deleted |
| `NB_TRAFFIC_EVENTS_LOCAL_MAX_EVENTS` | `500000` | Only about the newest this many rows are kept |

Both apply whether or not a consumer has shipped the rows. When retention drops
rows an enabled integration or the NDJSON export has not shipped yet, it logs a
warning naming the consumer and the count. Retention runs every minute. The cap
is computed from `seq`, so gaps from rejected duplicates make it keep slightly
fewer rows than the number. `NB_TRAFFIC_EVENTS_MAX_RETENTION` is no longer read.

### Export (shipping)

- The exporter reads rows after its cursor (`traffic_export_cursors` table),
  writes them, and only then advances the cursor. A crash re-sends a batch rather
  than losing it.
- The first sink is NDJSON files in `NB_TRAFFIC_EVENTS_EXPORT_DIR`, one JSON
  object per line. Files rotate by size or every hour, and old ones are removed
  after `NB_TRAFFIC_EVENTS_EXPORT_RETENTION`. Every common shipper tails files,
  so nothing vendor-specific is needed until Elastic or Sumo is chosen:

  | Platform | Shipper |
  | --- | --- |
  | Elastic | Filebeat `filestream` with the `ndjson` parser, or Elastic Agent |
  | Sumo Logic | Installed Collector local file source, or the OpenTelemetry collector `filelog` receiver |
  | Either | Fluent Bit `tail` input with the JSON parser |

- On GKE, the export directory is a volume shared with a shipper sidecar, or the
  node agent reads it from a `hostPath` or `emptyDir` mount.
- The NDJSON export is a local option next to event streaming. Prefer event
  streaming when the platform accepts HTTP; the files are for shippers that
  tail a directory.

Line format: the API's `NetworkTrafficEvent` plus `account_id`, `@timestamp`
(window end), `received_at` and `log_type: "traffic"`.

## Event streaming

Settings, Integrations, Event Streaming in the dashboard. The API follows the
upstream OpenAPI schema (`IntegrationResponse`, `CreateIntegrationRequest`) and
is served at `/api/integrations/event-streaming`, which the dashboard calls, and
at `/api/event-streaming`, the path in the spec. Permission module
`event_streaming`: owners and admins manage, auditors read.

**How it ships.** One shipper per enabled integration reads each source after
its own cursor, sends a batch, and moves the cursor only when the platform
accepted it. Delivery is at least once; a failed send is retried with backoff
up to 5 minutes. Sources:

- **Traffic events** from the local store, when the receiver is configured. A
  new integration starts at the oldest row still kept, so it drains the buffer.
- **Audit events** from the activity store. A new integration first ships the
  last `NB_EVENT_STREAMING_AUDIT_BACKFILL` (default `24h`).

Records are the NDJSON line format above (`log_type` `traffic`) and an audit
form with `@timestamp`, `log_type: "audit"`, `account_id`, `id`, `activity`,
`activity_code`, `message`, `initiator_id`, `initiator_name`,
`initiator_email`, `target_id` and `meta`.

| Platform | What is sent | Batch |
| --- | --- | --- |
| Generic HTTP | POST of newline-delimited JSON (`application/x-ndjson` unless a `Content-Type` header is set). With a body template, the template is rendered per record and the results are joined by newlines | 1000 records or 4 MiB, every 2s |
| Datadog | Logs intake v2, gzipped JSON array, record fields plus `ddsource`, `service`, `ddtags: log_type:<type>`. Only the Datadog intake URLs the dashboard offers are accepted | 1000 entries or 4 MiB, every 2s |
| Amazon S3 | One gzipped NDJSON object per batch at `<prefix>netbird/<log_type>/YYYY/MM/DD/HH/<integration>-<first>-<last>.ndjson.gz`. The key comes from the batch positions, so a resend overwrites rather than duplicates | 10000 records, every 60s |
| Amazon Data Firehose | `PutRecordBatch`, one newline-terminated record per event; only the records Firehose reports as failed are retried | 500 records or 3 MiB, every 2s |

- **Sumo Logic**: Generic HTTP to an HTTP Logs source URL; Sumo splits NDJSON
  into messages.
- **Elastic**: Generic HTTP to an Elastic Agent or Logstash HTTP input, or to
  `_bulk` with a body template that emits the action line and the document,
  `{"create":{}}` then `{{.Event}}` on the next line, plus an
  `Authorization: ApiKey ...` and `Content-Type: application/x-ndjson` header.
- **Body template**: Go `text/template`. Fields: `.ID`, `.Timestamp`
  (`time.Time`), `.Message`, `.InitiatorID`, `.TargetID`, `.Meta`,
  `.AccountID`, `.LogType`, and `.Event` (the whole record as raw JSON). The
  text fields come JSON-escaped, so the dashboard's default template, which puts
  them inside quotes, always produces valid JSON. For traffic events `.Message`
  is a summary such as `TCP laptop 100.72.0.10:52313 -> db 10.10.0.5:5432
  (start, end)` and `.Meta` is the whole event.

**Security.**

- Configs are encrypted with the store encryption key (`DataStoreEncryptionKey`,
  `store.encryptionKey`). Without one, integrations cannot be saved.
- The API masks API keys, AWS keys and every header value as `****`, keeping
  `Basic`/`Bearer` so the dashboard recognises the auth type. A value sent back
  masked keeps the stored secret, which is what the dashboard's toggle does.
- Generic HTTP must use `https`. `NB_EVENT_STREAMING_ALLOW_HTTP=true` allows
  plain http for labs.
- Outbound connections refuse loopback, link-local (including the cloud
  metadata address `169.254.169.254`) and multicast destinations, ignore proxy
  variables and follow no redirects. Private ranges stay reachable, for internal
  collectors.
- AWS calls use only the keys in the integration, never the host's credential
  chain, so an integration cannot borrow the GKE workload identity. Firehose is
  called directly with a SigV4-signed request; no extra AWS module is needed.

**HA.** Shippers run in every management process. Run one active management
replica, as the rest of this design already assumes, or every event is sent
once per replica.

## Configuration (management or combined server)

| Variable | Default | Meaning |
| --- | --- | --- |
| `NB_TRAFFIC_EVENTS_URL` | unset, feature off | URL peers dial, for example `https://netbird.example.com`. `https` uses TLS. The path is ignored |
| `NB_TRAFFIC_EVENTS_SECRET` | unset, feature off | HMAC key for flow tokens, at least 32 characters |
| `NB_TRAFFIC_EVENTS_INTERVAL` | `1m` | Client aggregation window |
| `NB_TRAFFIC_EVENTS_DNS_COLLECTION` | `false` | Also log DNS traffic to the NetBird resolver |
| `NB_TRAFFIC_EVENTS_EXIT_NODE_COLLECTION` | `false` | Also log traffic through exit nodes |
| `NB_TRAFFIC_EVENTS_STORE_ENGINE` | main store engine | `sqlite` or `postgres` |
| `NB_TRAFFIC_EVENTS_SQLITE_FILE` | `traffic_events.db` | Relative to the data directory |
| `NB_TRAFFIC_EVENTS_POSTGRES_DSN` | main store DSN | Postgres connection string |
| `NB_TRAFFIC_EVENTS_RETENTION` | `24h` | See retention |
| `NB_TRAFFIC_EVENTS_LOCAL_MAX_EVENTS` | `500000` | See retention |
| `NB_TRAFFIC_EVENTS_EXPORT_DIR` | unset, no export | NDJSON output directory |
| `NB_TRAFFIC_EVENTS_EXPORT_FILE_MAX_MB` | `100` | Rotate a file at this size |
| `NB_TRAFFIC_EVENTS_EXPORT_RETENTION` | `168h` | Delete rotated files older than this |

Event streaming takes `NB_EVENT_STREAMING_AUDIT_BACKFILL` (default `24h`) and
`NB_EVENT_STREAMING_ALLOW_HTTP` (default `false`), and works without the
traffic receiver, shipping audit events only.

The traffic feature is on only when both `URL` and `SECRET` are set. A malformed value
stops management from starting, rather than silently disabling the feature.

### Reverse proxy and dashboard

- The proxy in front of management must send `/flow.FlowService/*` to the
  management gRPC (h2c) upstream, the same as `/management.ManagementService/*`.
- The stock dashboard shows Traffic Events on self-hosted only when it thinks it
  is licensed. Set `NETBIRD_LICENSED=true` on the dashboard container. This also
  shows the other licensed screens (EDR, device approvals, notifications). Their
  APIs do not exist here, so management answers the GETs the dashboard makes on
  load with empty lists
  (`management/internals/server/licensed_stubs.go`) instead of 404 toasts.
  Those screens stay empty and cannot save.
- Turn it on in Settings, Networks, Traffic Events. Requires NetBird client
  v0.39 or newer.

## Client behaviour to know

- **Memory.** Unacknowledged events are kept in memory with no limit and retried
  for up to three months (`client/internal/netflow/manager.go`). The receiver
  must be up whenever collection is enabled, which is why management only
  enables it when the receiver is configured.
- **Kernel mode.** Linux in kernel mode reports no DROP events and no rule IDs.
  Userspace and netstack clients report both.
- **Linux userspace mode reports nothing by default.** When iptables or
  nftables is available, a userspace Linux client filters with the native
  firewall and installs a hooks-only userspace filter, and conntrack is only
  read in kernel mode. Such a client opens the flow stream but never sends an
  event. Set `NB_FORCE_USERSPACE_FIREWALL=true` on those clients (containers,
  hosts without the kernel module, `NB_WG_KERNEL_DISABLED=true`). macOS and
  Windows clients are not affected.
- **Noise.** Multicast and link-local traffic the host sends over the interface
  (SSDP to `239.255.255.250`, IPv6 router solicitations to `ff02::2`) shows up
  as rows with an IP and no name.
- **Bursts.** The client's event queue holds 100 events, and new events are
  dropped silently when it is full.
- **Packet counters.** In kernel mode they need the "Traffic Reporting (Kernel)"
  toggle. Userspace always counts.

## API

`GET /api/events/network-traffic`, following the upstream OpenAPI schema.

- **Paging.** `page` and `page_size` (up to 50000).
- **Filters.** `user_id`, `reporter_id`, `source_id`, `destination_id`,
  `protocol`, `type`, `connection_type`, `direction`, `search`, `start_date`,
  `end_date`.
- **Order.** Newest first by window start.
- **Permission.** The same as audit events: events read.
- **Counts.** `total_records` stops counting at 50000, so a broad query stays
  fast.

## Scale notes

- One aggregated row per peer, flow tuple and interval. 1000 peers with 50
  active tuples each comes to about 72M rows a day. Postgres takes that with the
  batch writer. Daily partitions with partition drops are the next step if
  retention deletes get slow.
- The receiver lives inside management, which is single-active. To scale it out
  later, run it as its own deployment: everything it needs is the store, the
  secret and the traffic DB, and the token already carries the account and peer.

## Local stack

`dev/okta-local` has it on: `up.sh` generates `TRAFFIC_EVENTS_SECRET`, Caddy
routes `/flow.FlowService/*`, the dashboard runs with `NETBIRD_LICENSED=true`,
and NDJSON lands in `dev/okta-local/data/export`. Two disposable test peers
run with `docker compose --profile clients up -d` once `CLIENT_SETUP_KEY` is
set in `.env`. They share a forwarder's network namespace so the
`localhost:8091` URLs management hands out reach the server, run with
`NB_FORCE_USERSPACE_FIREWALL=true` (see above), and keep their state in named
volumes so a recreate does not register a new peer.

`log-catcher` (same profile) is a fake log platform that prints what it
receives. Connect Generic HTTP with `http://log-catcher.local:8080/ingest` (the
dashboard refuses host names without a dot); the stack
sets `NB_EVENT_STREAMING_ALLOW_HTTP=true` for it. Watch it with
`docker compose logs -f log-catcher`.

The forwarders skip Caddy. Through Caddy every long-lived gRPC stream (Sync,
Job, Signal, flow events) is reset about every 60 seconds with
`RST_STREAM INTERNAL_ERROR` and Caddy logging `reading: i/o timeout`. Raising
Caddy's server and transport timeouts did not help, and the cause is still
open. Clients reconnect and resend unacknowledged events, so nothing is lost,
but a production proxy must be checked for the same behaviour.

## Not done yet

- Streaming reverse-proxy access logs.
- Audit events in the NDJSON export (they are streamed, not written to files).
- Notification APIs (stubbed with empty GET responses only).
- Leader election for shippers with more than one management replica.
