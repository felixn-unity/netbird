# Production on GCP: VMs, Cloud SQL, a global load balancer

How to run this fork in production on plain Compute Engine VMs, with Cloud SQL
for every store, one global load balancer in front, and relays with STUN in
several regions. The commands live in [`deploy/gcp/`](deploy/gcp): Terraform
(recommended) and an equivalent gcloud script. Both use the same VM startup
scripts.

## Why VMs and not GKE

Management and Signal run as **one active copy** (see
[RELAYS.md, Related limits](RELAYS.md#related-limits)). Event streaming also
assumes one copy, or every event is shipped twice. That takes away most of
what Kubernetes gives you, and what is left is cheaper on VMs:

- A relay needs its own public IP and sees clients' real addresses for STUN.
  On a VM that is just the VM's static IP. On GKE it is one load balancer per
  pod.
- The core is one VM in an autohealing group. Nothing on its disk matters.
- No cluster to upgrade, no ingress controller, no cert-manager.

Move to GKE only if your company already runs a GKE platform you are expected
to use.

## Layout

```text
                   clients worldwide
                          |
        one anycast IP, TLS at the nearest Google edge
                          |
          Global external Application Load Balancer
          /api /oauth2 /ws-proxy  -> netbird-api  (HTTPS)
          gRPC paths              -> netbird-grpc (HTTP/2)
          everything else         -> dashboard    (HTTP)
                          |
   region europe-west1    |
   +----------------------v--------------------+
   | core VM (regional MIG, size 1, no pub IP) |
   |   netbird-server :443 (TLS, self-signed)  |
   |   dashboard      :8080                    |
   +---------+---------------------------------+
             | private IP           | Cloud NAT -> Okta, registries,
   +---------v-----------+          |   event streaming endpoints
   | Cloud SQL Postgres  |
   | HA (two zones)      |
   +---------------------+

   relay VMs, each with its own static IP, TLS (Let's Encrypt) and STUN:
   relay-eu-0/1 (europe-west1)  relay-us-0/1 (us-central1)  relay-ap-0/1 (asia-southeast1)
```

| Piece | Runs as | Copies |
| --- | --- | --- |
| Combined server (management, Signal, SCIM, traffic events, event streaming) | The fork image, on the core VM | 1 |
| Dashboard | `netbirdio/dashboard` with `NETBIRD_LICENSED=true`, same VM | 1 |
| Postgres | Cloud SQL, Enterprise edition, `REGIONAL` (standby in a second zone) | 1 + standby |
| Relay with STUN | `netbirdio/relay` at the fork's base version, one per VM | 2 per region, at most 7 in total |

## What was checked

The core config in `deploy/gcp/vm/core-startup.sh` was run locally with the
fork image against Postgres, with external relays configured:

- It boots with the built-in relay and STUN off and hands peers the external
  relay and STUN lists.
- Every store goes to Postgres: main store (48 tables in `netbird`), activity
  (`netbird_events`), embedded IdP (`netbird_auth`), traffic events and access
  logs (follow the main store).
- **The VM holds no state.** After a run, the data directory holds only the
  GeoLite and geonames files, which are downloaded again. A container recreated
  with an empty data directory came back healthy and kept the IdP signing key,
  which lives in `netbird_auth`.
- Over TLS with HTTP/2: `/api/instance` (200, unauthenticated, used as the
  health check), `/oauth2/.well-known/openid-configuration` and a gRPC path all
  answer.

Not checked, because it needs a GCP project: the gcloud script and the
Terraform plan against real APIs (`terraform validate` passes, every gcloud
flag was checked against `gcloud --help`), the load balancer timeouts, and
zone failover. Test those before relying on them; see
[Before go-live](#before-go-live).

## The core VM

- Ubuntu 24.04, `e2-standard-4`, no public IP, OS Login, Shielded VM.
- The startup script runs on every boot. It reads settings from instance
  metadata and secrets from Secret Manager, writes `/etc/netbird/config.yaml`
  (mode 600), generates a self-signed certificate for the hop from the load
  balancer, and starts both containers with Docker Compose.
- The server listens on 443 with TLS. The load balancer does not verify the
  backend certificate, and Google encrypts that hop anyway; the certificate is
  there because HTTP/2 backends require TLS.
- The relay health endpoint (`:9000`) is bound to localhost. It does not work
  without the built-in relay, so nothing uses it. Health checks use
  `/api/instance`.
- Secrets never go into metadata or the startup script. The VM's service
  account can read only the six secrets it needs, and not the SCIM token itself
  (only its hash).

### Failover

| Failure | What happens | Time |
| --- | --- | --- |
| Server process crashes | Docker restarts it | ~10-20 s |
| Server hangs, or the VM dies | Autohealing (3 failed checks 10 s apart) recreates the VM, which installs Docker and pulls both images | ~3-4 min, estimated until measured |
| Zone outage | **Not guaranteed to fail over by itself.** See below | Manual: ~5 min |
| Cloud SQL primary zone fails | Cloud SQL switches to its standby | ~1 min |

During any of these, existing tunnels keep working. Logins, policy changes and
new peers wait until management is back.

To bring VM recovery down to about 1-2 minutes, bake a VM image with Docker
and both container images already in it, and use it in the template.

The health check (`/api/instance`) answers from memory and never queries the
database, so it checks liveness only. A Cloud SQL failover does not make
autohealing recreate the VM.

**Zone outages.** Google documents automatic cross-zone recovery for regional
groups with several VMs. It does not say a group of size 1 recreates its VM in
another zone when that zone fails. Plan for a manual step:

1. Confirm the old VM is gone or stopped. Never start a second management
   while the first can still reach the database.
2. Delete the instance and let the group pick a zone for the replacement:
   `gcloud compute instance-groups managed delete-instances netbird-core
   --region <region> --instances <name>`. If the group keeps trying the failed
   zone, resize it to 0 and back to 1.

This procedure is untested. Removing the failed zone from `core_zones` in
Terraform forces a new group, which fails while the backend services still
point at the old one, so do not use that in an emergency. Google's "simulate a
zonal outage" guide only restarts an application inside the VMs and does not
exercise the group, so it cannot test this either. Rehearse by deleting the VM
in a test project and watching where the replacement lands.

**Never two at once.** The group is size 1, proactive redistribution is off,
and updates replace delete-first (`max_surge 0`, replacement method
`RECREATE`). An image upgrade is therefore a short outage of about 2 minutes,
not a rolling deploy. Do not change these settings.

## The load balancer

- **Global external Application Load Balancer** (`EXTERNAL_MANAGED`), one
  anycast IPv4 address, Google-managed certificate, http redirects to https.
- Routes, copied from the local stack's Caddyfile (minus `/relay`, since relays
  are external):

  | Paths | Backend | Protocol | Timeout |
  | --- | --- | --- | --- |
  | `/management.ManagementService/*`, `/signalexchange.SignalExchange/*`, `/flow.FlowService/*` | `netbird-grpc` | HTTP2 | 86400 s |
  | `/api/*` (incl. SCIM), `/oauth2/*`, `/ws-proxy/*` | `netbird-api` | HTTPS | 3600 s |
  | everything else | `netbird-dashboard` | HTTP | 30 s |

- **Long-lived gRPC streams.** Management's `Sync` is a server stream: the load
  balancer ends it at the backend timeout (86400 s, the maximum), so every peer
  reconnects at least once a day. Bidirectional streams such as Signal stay
  open as long as data passes at least once per timeout. Google also does not
  promise a connection lasts that long (edge maintenance restarts it). Clients
  reconnect cleanly either way.
- **WebSockets** (`/ws-proxy`, the dashboard's browser SSH/RDP) are closed after
  24 hours, or after the backend timeout when idle.
- The load balancer keeps backend connections for 600 s. The server never
  closes idle connections itself, so there are no resets from that.
- A known issue on Google's load balancer: a gRPC client that half-closes
  immediately can hang some servers. Watch for unary calls that time out.
- A global load balancer speeds up TLS setup and routes over Google's network.
  Every request is still handled in the core region. Traffic between peers
  never passes through it.

## Relays

Each relay is a VM with a static IP, running `netbirdio/relay` with
`--network host`:

- `rels://<name>.<relay_domain>:443`, TLS from Let's Encrypt using the TLS-ALPN
  challenge on 443. No port 80 needed. **Create the DNS record before the VM
  first boots**, or reboot it after the record exists.
- STUN on UDP 3478. The first relay (by name) in each region is listed as that
  region's STUN server.
- Open to the world: TCP 443, UDP 443 (QUIC), UDP 3478. Health is bound to
  localhost; metrics listen on 9090 on every interface, so the firewall is
  what keeps them private. Never open 9090.
- Shared secret from Secret Manager (`netbird-relay-auth-secret`), the same one
  the core hands out tokens with.

The startup script reruns on every boot, so a new image or a rotated secret
needs only a reboot (`gcloud compute instances reset <name> --zone <zone>`).

**Relays outside GCP.** A relay needs no database and no GCP service. On AWS or
any Linux host with Docker, run `deploy/gcp/vm/relay-startup.sh` (Debian or Ubuntu, or a host with Docker
installed) with
`NB_RELAY_HOST`, `NB_RELAY_IMAGE` and `NB_RELAY_AUTH_SECRET` set (and optionally
`NB_RELAY_LE_EMAIL`), give it a static public IP, open the same three ports,
and add its URL to the relay list. See [RELAYS.md](RELAYS.md) for adding and
removing relays.

## Sizing for production

NetBird's "Control Plane Architecture & Hardware Minimum Recommendation"
(active-active, 5,000 users or peers) asks for:

| Component | Nodes | Per node |
| --- | --- | --- |
| Management | 2 | 4 vCPU / 8 GB |
| Signal | 2 | 4 vCPU / 8 GB |
| Dashboard | 2 | 2 vCPU / 4 GB |
| Control plane NATS | 3 | 2 vCPU / 4 GB |
| Redis | 2 | 2 vCPU / 4 GB |
| Traffic logs receiver, enricher, NATS | 2, 1–2, 3 | 4/8, 4/8, 2/4 |
| PostgreSQL | primary + replica | 2 vCPU / 8 GB |
| Relays | 2 per region | 2 vCPU / 4 GB, 1 Gbps or more |
| Load balancer | managed | gRPC streams and WebSocket on 443 |

Operational notes from the same document: under 5 ms between the core
services, SSD storage for NATS and Redis, and unmetered or high-bandwidth
relays.

**What applies to this fork.** The NATS clusters, the traffic logs pipeline
and active-active management are the commercial build. None of it is in this
repository, so this fork runs one management copy (see
[The core VM](#the-core-vm)), and traffic events are handled in the server
itself and shipped by event streaming ([TRAFFIC-EVENTS.md](TRAFFIC-EVENTS.md)).
Redis is optional here: `NB_CACHE_REDIS_ADDRESS` moves the IdP cache and
one-time tokens out of process memory, which only matters with more than one
management copy, so it is left out.

Mapped onto this layout:

| Here | Default | For 5,000 peers |
| --- | --- | --- |
| Core VM (management, signal, dashboard in one) | `e2-standard-4` (4 vCPU / 16 GB) | **`e2-standard-8` or `n2-standard-8`** (8 vCPU / 32 GB): the CPU of one management plus one signal node, since both run in one process |
| Cloud SQL, regional (HA standby) | `db-custom-2-7680` (2 vCPU / 7.5 GB) | Meets it. Watch CPU and connections after go-live. |
| Relays | `e2-standard-2` (2 vCPU / 8 GB), 2 per region | Meets it. e2-standard-2 egress is capped at 4 Gbps. |
| Load balancer | global external ALB | Meets it, with the stream limits in [The load balancer](#the-load-balancer). |

### The document's architecture, evaluated against this fork

| Hint | Status here | What it would take |
| --- | --- | --- |
| Two active management copies | **Not possible as is.** Peer update channels live in process memory (`management/internals/controllers/network_map/update_channel/updatechannel.go`), so a change made on one copy never reaches peers connected to the other. | A cross-copy update bus (NATS, or Postgres LISTEN/NOTIFY), plus Redis for shared caches, plus making event streaming shippers run on one copy only (two would race on the cursors and send duplicates). High-risk fork work: design first. |
| Two active signal copies | **Not possible as is, but prepared.** Signal already talks to a `messageDispatcher` interface (`signal/server/signal.go:66`). The open source module behind it (`netbirdio/signal-dispatcher`) only delivers within one process; the commercial build swaps in a NATS one. | A NATS-backed dispatcher. The smallest of the three steps. |
| Control plane NATS (3 nodes) | Not used. | Needed only for the two rows above. |
| Redis | Supported (`NB_CACHE_REDIS_ADDRESS`), not needed with one copy. | Memorystore when there is more than one management copy. One-time tokens are consumed with GET-and-delete, so they must be shared. |
| Separate traffic logs pipeline | **Different design.** Clients send traffic events to the core server, which keeps them in a bounded buffer in the main database and ships them. Telemetry and the control plane share one VM and one Cloud SQL instance. | Load test first. At 5,000 peers this is the most likely bottleneck; if it shows, move traffic events to their own database or service. |
| Managed load balancer, gRPC and WebSocket on 443 | Matches. | |
| Under 5 ms between core services | Matches: the core VM and Cloud SQL share a region. | |
| Relays 2 per region, 1 Gbps | Matches. | |
| Primary and replica Postgres | Matches (regional Cloud SQL). | |

**Recommendation.** Go live on the single core VM, sized up, and accept a few
minutes of control-plane outage on VM loss or upgrade; established tunnels keep
working through it. Before go-live, load test with simulated peers at the
expected count and watch core CPU, Cloud SQL CPU and traffic event ingestion.
Plan active-active only if that outage is unacceptable, in this order: NATS
signal dispatcher, Redis, then the management update bus.

Set the core size with `core_machine_type` in `terraform.tfvars` or
`CORE_MACHINE` in `config.sh`. A change recreates the core VM, so do it in a
maintenance window. Without a second management copy, the document's
zero-downtime upgrades are not reachable; the outage on upgrade or VM loss is
the one in [Failover](#failover).

## Deploying with Terraform (recommended)

```bash
cd deploy/gcp/terraform
cp terraform.tfvars.example terraform.tfvars   # project, domains, image
cp backend.tf.example backend.tf               # a locked-down GCS bucket
terraform init

# 1. The registry first, so the image can be pushed before any VM boots.
terraform apply -target=google_artifact_registry_repository.netbird

# 2. Build the fork's server image for amd64 and push it (from the repo root).
gcloud auth configure-docker europe-west1-docker.pkg.dev
docker buildx build --platform linux/amd64 -f combined/Dockerfile.multistage \
  -t europe-west1-docker.pkg.dev/<project>/netbird/server:<tag> --push .

# 3. Everything else.
terraform apply
terraform output dns_records
```

Then do [After the first deploy](#after-the-first-deploy).

Later changes: edit `terraform.tfvars` (a new `server_image` tag, a relay added
to `relays`) and apply. A change to the core template replaces the core VM,
delete-first.

Terraform generates the secrets and keeps them in its state, so the state
bucket must be readable only by the people who deploy. `datastore-enc-key`
encrypts data in the database: never let it change once data exists.

## Deploying with gcloud

```bash
cd deploy/gcp/gcloud
cp config.example.sh config.sh   # project, region, zones, domains, relays
./deploy.sh all                  # or step by step: apis iam network secrets sql
                                 #   registry image core lb relays dns
```

Steps skip resources that already exist, so rerunning after a failure carries
on. They do not change existing resources. `./deploy.sh roll-core` replaces the
core VM with a new template (new image tag or relay list), delete-first.

## After the first deploy

1. Create the A records from `terraform output dns_records` or
   `./deploy.sh dns`. The managed certificate is issued only once the domain
   points at the load balancer, which can take up to an hour.
2. Okta OIDC app: sign-in redirect `https://<domain>/oauth2/callback`; update
   the IdP connector in the dashboard with the same client.
3. Okta SCIM app: base URL `https://<domain>/api/scim/v2`, bearer token from
   `gcloud secrets versions access latest --secret netbird-scim-token`.
4. Check on a test peer: `netbird status -d` shows management and Signal
   connected, the relay list, and a home relay near the peer.
5. Event streaming: add endpoints in the dashboard. Only https endpoints are
   accepted.

The local dev stack's SQLite data is not migrated. Production starts empty.

## Operations

- **Upgrade the server:** build and push a new tag, then apply with the new
  `server_image` (or set `SERVER_TAG` and run `./deploy.sh image roll-core`).
  About 2 minutes of control-plane outage.
- **Upgrade relays:** change the image, then reboot relays one at a time.
  Peers move to another relay while one restarts.
- **Logs:** `gcloud compute ssh <vm> --tunnel-through-iap`, then
  `sudo docker compose -f /etc/netbird/docker-compose.yml logs -f netbird-server`
  on the core VM, or `sudo docker logs -f netbird-relay` on a relay. For Cloud Logging, install the Ops Agent and
  collect `/var/lib/docker/containers/*/*.log`.
- **Backups:** Cloud SQL daily backups (14 kept) and point-in-time recovery.
  That is everything; the VMs hold nothing.
- **Rotate the relay secret:** add a new secret version, roll the core, then
  reboot every relay. Peers reconnect with new tokens within the token TTL.

## gcloud or Terraform

Terraform. The stack is around 90 resources across several regions (network,
NAT, firewall, Cloud SQL, secrets, health checks, three backend services, URL
maps, proxies, forwarding rules, the core group, and a VM, IP and subnet per
relay). Terraform shows what will change before it changes, updates existing
resources, adds or removes a relay with one line, and tears down cleanly. The
gcloud script creates the same stack and is handy to read or for a one-off
test project, but it cannot update or remove anything.

## Before go-live

- [ ] Size the core VM for the expected peer count (see
      [Sizing for production](#sizing-for-production)): 8 vCPU for 5,000 peers.
- [ ] Load test with simulated peers at the expected count, including traffic
      events, and check core CPU and Cloud SQL CPU.
- [ ] Apply in a test project end to end.
- [ ] A peer stays connected for a day through the load balancer without
      repeated reconnects in its log.
- [ ] Recreate the core VM (delete it) and time the recovery.
- [ ] Rehearse the manual zone failover in a test project.
- [ ] Trigger a Cloud SQL failover and confirm the server reconnects.
- [ ] Block UDP between two test peers in different regions and confirm they
      connect through relays.
- [ ] Okta login, SCIM sync and an event streaming endpoint work against the
      new domain.
