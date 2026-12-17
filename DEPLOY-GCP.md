# Production on GCP: VMs, Cloud SQL, a global load balancer

How to run this fork in production on plain Compute Engine VMs, with Cloud SQL
for every store, one global load balancer in front, and relays with STUN in
several regions. The commands live in [`deploy/gcp/`](deploy/gcp): Terraform
(recommended) and an equivalent gcloud script. Both use the same VM startup
scripts.

## Production runbook

The order to follow when going live. Each step links to the details.

**Before you start**

- A dedicated GCP project with billing, and Owner on it for whoever deploys
  (Terraform creates service accounts, IAM bindings, private service access
  and secrets).
- Tools: `gcloud`, Terraform 1.5 or newer, Docker with `buildx`.
- Control of DNS for two names: the control plane (`netbird.example.com`) and a
  relay zone (`*.relay.example.com`, one A record per relay).
- Admin on the Okta tenant: the OIDC app and the SCIM app move to the new
  domain.
- Decisions, written into `terraform.tfvars`:

  | Setting | Decide |
  | --- | --- |
  | `region`, `core_zones` | Where the control plane and database live: closest to most users and to Okta |
  | `core_machine_type` | From the expected peer count, see [Sizing](#sizing-for-production) (`e2-standard-8` for 5,000) |
  | `sql_tier` | `db-custom-2-7680` unless the load test says otherwise |
  | `relays` | Regions with users, 2 relays each, 7 at most |
  | `server_image` tag | The fork commit being released, e.g. `v0.85.0-fork1` |
  | `relay_le_email` | A team mailbox for Let's Encrypt expiry notices |

**Steps**

1. Create the Terraform state bucket, or a Terraform Enterprise workspace
   ([With Terraform Enterprise](#with-terraform-enterprise)) (commands in
   `deploy/gcp/terraform/backend.tf.example`), readable only by deployers.
2. Run the load test and the test-project rehearsal from
   [Before go-live](#before-go-live) in a separate project first.
3. Deploy: [with gcloud](#deploying-with-gcloud) to begin with, or
   [with Terraform](#deploying-with-terraform-recommended).
4. Create the DNS records and wait for the managed certificate
   ([After the first deploy](#after-the-first-deploy), step 1).
5. **Create the owner account at once** (step 2 there). Until it exists,
   anyone who reaches the site can claim the instance.
6. Connect Okta OIDC and SCIM, check a test peer, add event streaming
   endpoints (steps 3 to 6).
7. Turn on [monitoring](#monitoring).
8. Enroll peers with `netbird up --management-url https://<domain>`, through
   Okta login or a new setup key. Production starts empty: peers from the dev
   stack enroll again.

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

## Network exposure

Everything open to `0.0.0.0/0`:

| Target | Port | Why |
| --- | --- | --- |
| Load balancer IP | TCP 443 | Management and Signal gRPC, REST API and SCIM, OIDC, dashboard, browser SSH/RDP WebSocket |
| Load balancer IP | TCP 80 | Redirect to https only. Can be dropped. |
| Each relay's static IP | TCP 443 | Relay over WebSocket with TLS, and the Let's Encrypt TLS-ALPN challenge |
| Each relay's static IP | UDP 443 | Relay over QUIC |
| Each relay's static IP | UDP 3478 | STUN |

The load balancer ports are not firewall rules: Google's edge accepts only the
forwarding rules' ports. The relay rule is `netbird-allow-relay`.

Not open to the world:

| Target | Port | Source |
| --- | --- | --- |
| Core VM (no public IP) | TCP 443, 8080 | Google load balancer and health check ranges `130.211.0.0/22`, `35.191.0.0/16` |
| Core and relay VMs | TCP 22 | IAP only, `35.235.240.0/20` |
| Cloud SQL | TCP 5432 | Private IP, inside the VPC |
| Relay metrics | TCP 9090 | Nothing. Listens on all interfaces, so never open it. |

Outbound: the core VM reaches Okta, the container registries and event
streaming endpoints on TCP 443 through Cloud NAT. Relays use their own public
IPs for Let's Encrypt and image pulls.

Peers need nothing inbound on the platform. Direct tunnels between peers use
the clients' own UDP port (51820 by default) and NAT traversal; where that
fails, traffic goes through the relays above.

### Service accounts and firewall rules

Every VM has its own service account, and every firewall rule targets service
accounts, never network tags:

| VM | Service account |
| --- | --- |
| Core (whichever VM the group runs) | `netbird-core@<project>.iam.gserviceaccount.com` |
| Each relay | `nb-<relay name>@<project>.iam.gserviceaccount.com`, e.g. `nb-relay-eu-0` |

`terraform output core_service_account relay_service_accounts` or
`./deploy.sh sas` prints them. The rules:

| Rule | Source | Target | Ports |
| --- | --- | --- | --- |
| `netbird-allow-lb` | `130.211.0.0/22`, `35.191.0.0/16` | core | TCP 443, 8080 |
| `netbird-allow-iap-ssh` | `35.235.240.0/20` (IAP) | core and every relay | TCP 22 |
| `netbird-allow-ssh` (optional) | `SSH_ALLOWED_RANGES` / `ssh_allowed_ranges` | every relay | TCP 22 |
| `netbird-allow-relay` | `0.0.0.0/0` | every relay | TCP 443, UDP 443, UDP 3478 |

**SSH.** No VM has SSH open to the internet. Two ways in, and both also need
OS Login, which only `SSH_ADMINS` (`ssh_admins` in Terraform) members and
project Owners have:

- **IAP** (`35.235.240.0/20`). That range is not a set of users: it is
  Google's Identity-Aware Proxy, which forwards a TCP connection only after it
  has authenticated a Google identity and checked that it holds
  `roles/iap.tunnelResourceAccessor`. The firewall cannot see the user's own
  address, so IP allowlisting for IAP is done in IAP itself, with an access
  level (Access Context Manager, by IP range) on the IAP tunnel permission.
  This is the only way to the core VM, which has no public IP.
  Use: `gcloud compute ssh <vm> --zone <zone> --tunnel-through-iap`.
- **Allowlisted ranges, relays only.** `SSH_ALLOWED_RANGES` opens port 22 on the
  relays' public IPs to the listed ranges, e.g. office or VPN egress addresses.
  `/0` ranges are refused.

To rely on allowlisted IPs only, set `SSH_VIA_IAP=false`: the relays stay
reachable from the allowlist, and the core VM is then reachable only from
inside the VPC.

**When a central firewall repository owns the rules**, set
`manage_firewall = false` (or `MANAGE_FIREWALL=false` in `config.sh`) and
raise the three rules there against the service accounts above. Order matters:

1. Create the service accounts first:
   `terraform apply -target=google_service_account.core -target=google_service_account.relay`
   (or `./deploy.sh iam`).
2. Get the firewall rules merged and applied.
3. Apply the rest. A core VM that boots before the load balancer rule exists
   fails its health checks and is recreated every few minutes; a relay that
   boots before 443 is open fails the Let's Encrypt challenge until it is
   rebooted.

Expect a security review on two of them (the optional SSH rule lists
specific ranges, so it should not): `netbird-allow-relay` is open to
`0.0.0.0/0` (justification: relays and STUN must be reachable by every peer
from any network, and carry only end-to-end encrypted tunnel traffic), and
`netbird-allow-lb` includes TCP 8080, which is plain HTTP from the load
balancer to the dashboard container (traffic from the internet is TLS up to
Google's edge, and the hop after it stays on Google's network).

**Deploying into a shared VPC** (a host project's network, with Cloud SQL
private access and NAT owned by the network team) is not supported by this
Terraform yet: it creates its own network, subnets, NAT and the Cloud SQL
peering. That would need variables for the host network and subnets and those
resources skipped. Check with the network team too that VMs in the project may
have external IPs (the `compute.vmExternalIpAccess` org policy), since relays
need them.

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

### With Terraform Enterprise

The same configuration runs as a Terraform Enterprise workspace:

- Use the `cloud` block in `backend.tf.example` instead of the GCS backend.
  Skip step 1 of the runbook (the state bucket).
- **State holds the secrets** (database password, datastore encryption key,
  relay secret, SCIM token). Limit state read access in the workspace to the
  people who deploy, and never let `datastore-enc-key` change once there is
  data.
- GCP credentials: prefer dynamic provider credentials (workload identity
  federation, `TFC_GCP_PROVIDER_AUTH=true` with
  `TFC_GCP_RUN_SERVICE_ACCOUNT_EMAIL` and `TFC_GCP_WORKLOAD_PROVIDER_NAME` as
  workspace environment variables) over a stored service account key. The
  service account needs Owner on the project, or the equivalent admin roles.
- Set the values from `terraform.tfvars.example` as workspace variables.
- The image build (step 2 above) is not a Terraform step: run it from a
  workstation or CI, then the targeted apply for the registry
  (`-target=google_artifact_registry_repository.netbird`, from the CLI or as a
  targeted run) comes before it, and the full apply after.

## Deploying with gcloud

The starting point: one script, readable top to bottom, no state to manage.
Run it from the repo checkout on a workstation with `gcloud`, Docker
(`buildx`) and `openssl`, logged in as a project Owner.

```bash
cd deploy/gcp/gcloud
cp config.example.sh config.sh     # project, region, zones, domains, relays,
                                   # sizes, SSH settings, MANAGE_FIREWALL
gcloud auth login
```

If the firewall rules are yours (`MANAGE_FIREWALL=true`), one command builds
everything:

```bash
./deploy.sh all       # apis iam network secrets sql registry image core lb
                      # relays dns, then ssh-access
```

If a central firewall repository owns them (`MANAGE_FIREWALL=false`), stop
after the service accounts and raise the rules first (see
[Service accounts and firewall rules](#service-accounts-and-firewall-rules)):

```bash
./deploy.sh apis iam sas           # creates and prints the service accounts
#   ... firewall rules merged and applied centrally ...
./deploy.sh network secrets sql registry image core lb relays dns ssh-access
```

Then:

```bash
#   ... create the DNS records ./deploy.sh dns printed, wait for certificates ...
./deploy.sh monitoring             # uptime checks for the API and each relay
```

| Step | Creates |
| --- | --- |
| `apis` | Enables the GCP APIs |
| `iam` | `netbird-core` and one `nb-<relay>` service account per relay, with log and metric writing |
| `network` | VPC, core subnet, Cloud SQL peering, router and NAT, then `firewall` |
| `firewall` | The service-account rules, unless `MANAGE_FIREWALL=false` |
| `sas` | Prints the service accounts, for central firewall rules |
| `secrets` | Generates every secret in Secret Manager and grants each VM only its own |
| `sql` | Cloud SQL Postgres (regional), the three databases and the user |
| `registry`, `image` | Artifact Registry, then builds and pushes the fork's server image for `SERVER_TAG` |
| `core` | Health check, instance template and the core group |
| `lb` | Backends, URL map, managed certificate, global IP and forwarding rules |
| `relays` | Relay subnets, static IPs and VMs |
| `dns` | Prints the A records to create |
| `ssh-access` | Grants `SSH_ADMINS` IAP tunnel access and OS Login with sudo |
| `monitoring` | Uptime checks; run once DNS and certificates work |
| `roll-core` | Replaces the core VM with a new template (new `SERVER_TAG` or relay list), delete-first |

Steps skip resources that already exist, so rerunning after a failure carries
on. They never change or delete an existing resource: to change a firewall
rule, a machine size or a database tier, change it by hand with `gcloud` (or
delete it and rerun the step), or move to Terraform.

**Moving to Terraform later.** The names match, so the gcloud-built stack can
be imported resource by resource (`terraform import`), but that is real work
for around 90 resources. If Terraform is the long-term tool, switch before the
production deploy, not after.

## After the first deploy

1. Create the A records from `terraform output dns_records` or
   `./deploy.sh dns`. The managed certificate is issued only once the domain
   points at the load balancer, which can take up to an hour.
2. **Owner account.** On an empty database `POST /api/setup` is
   unauthenticated and creates the first owner, so whoever gets there first
   owns the instance. Open `https://<domain>` as soon as the certificate is
   active and create the owner (a local account in the embedded IdP, kept as
   break-glass access next to Okta). Confirm it is closed:
   `curl -s https://<domain>/api/instance` must show `"setup_required":false`.
   To close the window completely, keep the domain out of DNS and reach the
   load balancer IP with `curl --resolve` until this is done.
3. Okta OIDC app: sign-in redirect `https://<domain>/oauth2/callback`. In the
   dashboard, add Okta as the identity provider with the same client (the
   client secret is entered there only).
4. Okta SCIM app: base URL `https://<domain>/api/scim/v2`, bearer token from
   `gcloud secrets versions access latest --secret netbird-scim-token`. Paste
   it into Okta directly; do not store it elsewhere.
5. Check on a test peer: `netbird status -d` shows management and Signal
   connected, the relay list, and a home relay near the peer.
6. Event streaming: add endpoints in the dashboard. Only https endpoints are
   accepted. A new integration backfills the last 24 hours of audit events
   (`NB_EVENT_STREAMING_AUDIT_BACKFILL`), and the traffic event buffer.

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
- **Roll back the server:** apply with the previous `server_image` tag (or set
  the old `SERVER_TAG` and run `./deploy.sh roll-core`). Safe only if the new
  version ran no store migration; for a release that changes the schema, take
  an on-demand Cloud SQL backup first
  (`gcloud sql backups create --instance <instance>`) and restore it with the
  old image if you roll back.
- **Restore the database:** point-in-time recovery clones into a new instance
  (`gcloud sql instances clone <instance> <new> --point-in-time <RFC3339>`).
  Stop the core group first (resize to 0), point `netbird-db-host` at the
  clone, then resize to 1. The clone is outside Terraform state, so with
  Terraform prefer restoring a daily backup into the existing instance
  (`gcloud sql backups restore <backup-id> --restore-instance <instance>`) and
  use a clone only when you need a point in time. Rehearse it once before
  go-live.

## Monitoring

Nothing is created by the deploy scripts. The minimum, in Cloud Monitoring:

```bash
# Control plane: the same unauthenticated, database-free endpoint the
# health check uses, probed from several regions every minute.
gcloud monitoring uptime create netbird-api \
  --resource-type uptime-url \
  --resource-labels host=<domain>,project_id=<project> \
  --protocol https --path /api/instance --period 1 --status-codes 200

# Each relay: TLS on 443.
gcloud monitoring uptime create netbird-relay-eu-0 \
  --resource-type uptime-url \
  --resource-labels host=relay-eu-0.<relay_domain>,project_id=<project> \
  --protocol tcp --port 443 --period 5
```

Then add alert policies, with a notification channel for the team, on:

- the uptime checks failing;
- the core group having no healthy instance (load balancer backend health);
- Cloud SQL CPU above 80 % and disk above 80 %, and the instance not up;
- core VM CPU above 80 % for 15 minutes (the sign to size up);
- the managed certificate and relay certificates: the uptime checks catch an
  expired one.

Event streaming delivery problems show only in the server log (retry warnings),
so ship the core VM's container logs to Cloud Logging with the Ops Agent and
alert on `event streaming` warnings.

## gcloud or Terraform

Start with gcloud: it is the quickest way to a working stack and easy to read.
Terraform is the better long-term tool. The stack is around 90 resources
across several regions, and Terraform shows what will change before it
changes, updates existing resources, adds or removes a relay with one line,
and tears down cleanly, where the gcloud script only creates. Since importing
a gcloud-built stack is real work, decide before the production deploy which
one runs it.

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
- [ ] Restore a Cloud SQL backup in the test project and confirm the server
      comes back with its data.
- [ ] Monitoring and alerts are in place ([Monitoring](#monitoring)).
- [ ] Okta login, SCIM sync and an event streaming endpoint work against the
      new domain.
