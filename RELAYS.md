# Global relays on GKE

How to run NetBird relays in several regions for this fork, so peers that cannot
connect directly always have a nearby, redundant relay. Everything here is read
from the code in this repository; file references point at the rule each
decision rests on.

Relays are simpler on plain VMs than on GKE: each VM has its own static IP, so
there is no load balancer per pod. [DEPLOY-GCP.md](DEPLOY-GCP.md#relays) and
`deploy/gcp/` set them up that way, on GCP or any other cloud. The GKE layout
below stays valid if you run on GKE anyway.

## What a relay does

Peers first try a direct WireGuard® connection (ICE, with STUN for NAT
discovery). When that fails, traffic goes through a relay over TLS. Relays are
end-to-end encrypted transport only: they never see plaintext. They hold no
persistent state, so they scale and fail over freely, with one rule: **every
relay instance needs its own public address** (see below).

## How clients use relays

1. **Management sends every peer the same list** of relay URLs from its config
   (`Relay.Addresses`), with short-lived credentials
   (`management/internals/shared/grpc/token_mgr.go`). Changing the list in
   management reaches connected peers on their next sync.
2. **Each peer races the list and keeps the first relay that answers** as its
   "home" relay (`shared/relay/client/picker.go:38`). At most 7 connections
   start at once (`picker.go:17`). In practice this is a latency race, so
   a peer in Singapore homes on the Singapore relay without any GeoDNS.
3. **The relay tells the peer its instance address**, which is the relay's
   `--exposed-address` (`relay/server/handshake.go`). Peers exchange that
   address through Signal when they connect.
4. **Two peers in different regions meet on one relay**: the controller peer's
   home relay (`client/internal/peer/worker_relay.go:130`). The controller is
   the peer with the higher public key (`client/internal/peer/conn.go:1392`),
   so either peer's region can be chosen. The other peer opens a second, "foreign"
   connection to that relay (`shared/relay/client/manager.go`).
5. **When a relay dies, its peers reconnect** to the next fastest one, with
   backoff (`shared/relay/client/guard.go`). Peer-to-peer tunnels on that relay
   re-establish over the new home relay.

### Why each instance needs a unique address

Relays keep their connected peers in memory, per process (`relay/server/relay.go`).
If two replicas share one exposed address, two peers on different replicas both
believe they are on the same relay and wait for each other forever. The code
states the intended design (`relay/cmd/root.go:34`): peers may reach relays
through a common name, but each instance's own address is what gets
distributed. So:

- Every pod gets a unique `NB_EXPOSED_ADDRESS`, such as
  `rels://relay-eu-0.relay.example.com:443`, that resolves to that pod alone.
- Management lists those per-instance URLs. A shared load-balanced name in front
  of several replicas is only safe for the *home* pick and adds nothing over
  listing the instances, so this design does not use one.

## Topology

| Region | Instances | Addresses |
| --- | --- | --- |
| europe-west1 | 2 | `relay-eu-0`, `relay-eu-1` |
| us-central1 | 2 | `relay-us-0`, `relay-us-1` |
| asia-southeast1 | 2 | `relay-ap-0`, `relay-ap-1` |

- Two instances per region give zonal redundancy; spread them across zones.
- Six URLs stay under the picker's 7 concurrent connections, so every relay is
  raced at once. With more than 7, later URLs only start once earlier attempts
  finish, which slows the first connection. Add regions rather than replicas.
- Each region is its own GKE cluster (or one regional cluster per region), so a
  regional outage takes out only that region's relays.
- Relays are independent of management. A relay region can run without
  management, Signal or the database in that region.

## Per-instance requirements

| Need | Value |
| --- | --- |
| Image | `netbirdio/relay:<same version as management>` (unchanged in this fork) |
| Exposed address | `rels://<unique-host>:443` |
| TCP 443 | WebSocket transport, path `/relay` (`shared/relay/constants.go`) |
| UDP 443 | QUIC transport; only when the relay terminates TLS itself (`relay/server/server.go:149`) |
| UDP 3478 | Embedded STUN (`--enable-stun`), optional but recommended |
| TLS | Certificate for the unique host, in the pod (`--tls-cert-file`, `--tls-key-file`) |
| Auth | `NB_AUTH_SECRET` equal to management's `Relay.Secret` (legacy tokens), or peer auth (below) |
| 9000 | `/health` (readiness only, see Probes) |
| 9090 | Prometheus `/metrics` |

Every flag is also an environment variable: `--exposed-address` becomes
`NB_EXPOSED_ADDRESS` (`relay/cmd/env.go`).

**Keep TLS in the pod and use an L4 passthrough load balancer.** An L7 load
balancer (Ingress, Gateway) terminates TLS, which disables QUIC and leaves only
WebSocket. QUIC matters for throughput and for networks that handle UDP better.

## GKE resources per region

Below is a complete example for `europe-west1`. Repeat per region with the
region code changed.

### Certificate

One wildcard certificate covers every instance. With cert-manager and Cloud DNS
(DNS-01):

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: relay-wildcard
  namespace: netbird-relay
spec:
  secretName: relay-tls
  dnsNames:
    - "*.relay.example.com"
  issuerRef:
    kind: ClusterIssuer
    name: letsencrypt-dns01
```

The relay reads the files once at start; a renewal needs a rolling restart
(cert-manager plus a reloader such as stakater/Reloader handles this).

### Auth secret

```bash
kubectl -n netbird-relay create secret generic relay-auth \
  --from-literal=secret="$(openssl rand -base64 32)"
```

The same value goes into management's `Relay.Secret`. Keep it in Secret
Manager and sync it to each cluster (External Secrets or the Secret Manager CSI
driver) rather than copying by hand.

### StatefulSet

A StatefulSet gives each pod a stable name, which becomes its unique address.

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: relay-eu
  namespace: netbird-relay
spec:
  serviceName: relay-eu
  replicas: 2
  podManagementPolicy: Parallel
  selector:
    matchLabels: {app: netbird-relay}
  template:
    metadata:
      labels: {app: netbird-relay}
    spec:
      topologySpreadConstraints:
        - maxSkew: 1
          topologyKey: topology.kubernetes.io/zone
          whenUnsatisfiable: DoNotSchedule
          labelSelector:
            matchLabels: {app: netbird-relay}
      terminationGracePeriodSeconds: 30
      containers:
        - name: relay
          image: netbirdio/relay:<version>
          env:
            - name: POD_NAME
              valueFrom: {fieldRef: {fieldPath: metadata.name}}
            - name: NB_EXPOSED_ADDRESS
              value: "rels://$(POD_NAME).relay.example.com:443"
            - name: NB_LISTEN_ADDRESS
              value: ":443"
            - name: NB_TLS_CERT_FILE
              value: /tls/tls.crt
            - name: NB_TLS_KEY_FILE
              value: /tls/tls.key
            - name: NB_AUTH_SECRET
              valueFrom: {secretKeyRef: {name: relay-auth, key: secret}}
            - name: NB_ENABLE_STUN
              value: "true"
            - name: NB_STUN_PORTS
              value: "3478"
            - name: NB_LOG_LEVEL
              value: info
          ports:
            - {name: wss, containerPort: 443, protocol: TCP}
            - {name: quic, containerPort: 443, protocol: UDP}
            - {name: stun, containerPort: 3478, protocol: UDP}
            - {name: health, containerPort: 9000, protocol: TCP}
            - {name: metrics, containerPort: 9090, protocol: TCP}
          readinessProbe:
            httpGet: {path: /health, port: health}
            periodSeconds: 15
            failureThreshold: 3
          livenessProbe:
            tcpSocket: {port: wss}
            periodSeconds: 10
            failureThreshold: 6
          resources:
            requests: {cpu: "1", memory: 512Mi}
            limits: {memory: 1Gi}
          volumeMounts:
            - {name: tls, mountPath: /tls, readOnly: true}
      volumes:
        - name: tls
          secret: {secretName: relay-tls}
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: relay-eu
  namespace: netbird-relay
spec:
  maxUnavailable: 1
  selector:
    matchLabels: {app: netbird-relay}
```

The pod name (`relay-eu-0`, `relay-eu-1`) is used directly as the host name, so
name the StatefulSet `relay-<region>`.

### One load balancer per pod

Each pod gets its own external passthrough Network Load Balancer, with a reserved
static IP, selecting that pod by name. TCP and UDP share the IP:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: relay-eu-0
  namespace: netbird-relay
  annotations:
    cloud.google.com/l4-rbs: "enabled"
    networking.gke.io/load-balancer-ip-addresses: relay-eu-0-ip
spec:
  type: LoadBalancer
  externalTrafficPolicy: Local
  selector:
    statefulset.kubernetes.io/pod-name: relay-eu-0
  ports:
    - {name: wss, port: 443, targetPort: 443, protocol: TCP}
    - {name: quic, port: 443, targetPort: 443, protocol: UDP}
    - {name: stun, port: 3478, targetPort: 3478, protocol: UDP}
```

- `cloud.google.com/l4-rbs` selects the backend-service-based NLB, which is
  what allows TCP and UDP on one Service. Confirm mixed-protocol support for your
  GKE version before rollout.
- `externalTrafficPolicy: Local` keeps the client's source IP, which STUN must
  see to report the right reflexive address.
- Reserve the static IPs first, one per pod:
  `gcloud compute addresses create relay-eu-0-ip --region europe-west1`.

### DNS

One A record per pod, pointing at its static IP:

```text
relay-eu-0.relay.example.com  A  <relay-eu-0-ip>
relay-eu-1.relay.example.com  A  <relay-eu-1-ip>
```

Manage them in Terraform next to the IP reservations, or with ExternalDNS
reading the Services. Static IPs mean the records never change on pod restarts.

### Node pool

Relays are bandwidth-bound. Run them on a dedicated node pool (taint plus
toleration) with machine types that have high egress bandwidth, and size CPU from
the `netbird_relay_*` metrics after a load test. Scaling out means adding a pod,
its Service, its IP and its DNS record, then listing it in management.

## Management configuration

### Standalone management (`management.json`)

```json
"Relay": {
  "Addresses": [
    "rels://relay-eu-0.relay.example.com:443",
    "rels://relay-eu-1.relay.example.com:443",
    "rels://relay-us-0.relay.example.com:443",
    "rels://relay-us-1.relay.example.com:443",
    "rels://relay-ap-0.relay.example.com:443",
    "rels://relay-ap-1.relay.example.com:443"
  ],
  "CredentialsTTL": "24h",
  "Secret": "<relay-auth secret>"
},
"Stuns": [
  {"Proto": "udp", "URI": "stun:relay-eu-0.relay.example.com:3478"},
  {"Proto": "udp", "URI": "stun:relay-us-0.relay.example.com:3478"},
  {"Proto": "udp", "URI": "stun:relay-ap-0.relay.example.com:3478"}
]
```

### Combined server (`config.yaml`)

Setting `relays` turns off the embedded relay; setting `stuns` turns off the
embedded STUN (`combined/cmd/config.go:354`, `:370`):

```yaml
server:
  relays:
    addresses:
      - "rels://relay-eu-0.relay.example.com:443"
      - "rels://relay-eu-1.relay.example.com:443"
      - "rels://relay-us-0.relay.example.com:443"
      - "rels://relay-us-1.relay.example.com:443"
      - "rels://relay-ap-0.relay.example.com:443"
      - "rels://relay-ap-1.relay.example.com:443"
    credentialsTTL: "24h"
    secret: "<relay-auth secret>"
  stuns:
    - uri: "stun:relay-eu-0.relay.example.com:3478"
    - uri: "stun:relay-us-0.relay.example.com:3478"
    - uri: "stun:relay-ap-0.relay.example.com:3478"
```

Restart management after changing the list; peers pick it up on their next
sync.

## Adding and removing relays

### What the main stack runs today

The combined server (`netbird-server`) has its own relay and STUN built in.
With no `relays` or `stuns` in `config.yaml` it hands peers one relay, its own
address (`rel://` or `rels://` from `exposedAddress`), and one STUN server on
UDP 3478. The startup log shows what it hands out:

```text
Relay addresses: [rel://localhost:8091]
STUN server listening on UDP port 3478
```

That works from one location. Peers far from it get slow relayed traffic, and a
management outage also takes out the only relay.

### The switch is all or nothing

- Listing any address under `server.relays` turns the built-in relay off. Peers
  get exactly that list (`combined/cmd/config.go:354`).
- Listing any server under `server.stuns` turns the built-in STUN off, and
  peers get exactly that list (`combined/cmd/config.go:370`).

There is no "built-in plus external". If you want a relay in the management
region, deploy it as a standalone relay pod there and list it like the others.

### Moving from the built-in relay to standalone relays

1. Deploy the relays per region as described above: a StatefulSet, one load
   balancer and static IP per pod, an A record per pod, a certificate, and STUN
   on (`NB_ENABLE_STUN=true`, UDP 3478). Include the management region.
2. Give every relay the same `NB_AUTH_SECRET`, and put that value in
   `server.relays.secret`. The built-in relay used `server.authSecret`; reusing
   it is fine, a new one is cleaner.
3. Check each relay from outside before listing it (see
   [Verification after rollout](#verification-after-rollout), step 1), and
   check STUN answers on UDP 3478.
4. Add both lists to `config.yaml`:

   ```yaml
   server:
     relays:
       addresses:
         - "rels://relay-eu-0.relay.example.com:443"
         - "rels://relay-us-0.relay.example.com:443"
         - "rels://relay-ap-0.relay.example.com:443"
       credentialsTTL: "24h"
       secret: "<relay auth secret>"
     stuns:
       - uri: "stun:relay-eu-0.relay.example.com:3478"
         proto: "udp"
       - uri: "stun:relay-us-0.relay.example.com:3478"
         proto: "udp"
   ```

5. Restart `netbird-server`. The log should no longer say "Relay server
   created" or "STUN server listening", and `Relay addresses:` should show the
   new list.
6. On a test peer, `netbird status -d` lists the new relays and a home relay
   near the peer. Existing tunnels move over on the next sync.
7. Close UDP 3478 and stop routing relay traffic to `netbird-server` on its
   load balancer. It now serves only the dashboard API, gRPC and SCIM.

Roll back by removing both lists and restarting; the built-in relay and STUN
come back.

### Adding a relay or a region

1. Reserve the IP, create the Service and DNS record, and scale the StatefulSet
   (or create the region's StatefulSet).
2. Wait for readiness: it dials its own public address, so ready means the
   certificate and DNS work.
3. Add its `rels://` address to `server.relays.addresses`, and its STUN URI to
   `server.stuns` when it is the first relay in that region.
4. Restart management. Peers get the list on their next sync.

Keep the list at 7 or fewer (see [Topology](#topology)). One STUN server per
region is enough.

### Removing a relay

Take it out of the list before the pod goes away:

1. Remove its address (and STUN URI) from `config.yaml` and restart management.
2. Wait at least a few minutes, so peers resync and pick another home relay.
   Peers still connected to it move when it disappears, with backoff.
3. Then delete the pod, its Service, IP and DNS record. With a StatefulSet,
   remove the highest-numbered pod so the names of the others stay valid.

## Authentication

Two models exist; this deployment starts with the first.

1. **Shared secret (legacy tokens).** Management signs relay tokens with
   `Relay.Secret`; every relay verifies with the same `NB_AUTH_SECRET`
   (`relay/cmd/root.go:68`). Simple, but every relay holds a secret that can mint
   tokens. Rotate by changing management and all relays together.
2. **Peer auth (bound tokens), the long-term model.** Management signs tokens
   bound to each peer's keys with an Ed25519 key (`PeerAuth.SigningKeyFile`) and
   logs the public key at start ("peer auth signing key id …, public key …",
   `token_mgr.go:404`). Relays only hold public keys, so a compromised relay
   cannot mint tokens. Rollout order:
   1. Give every relay `NB_PEER_AUTH_PUBLIC_KEYS=<base64 key>` and
      `NB_PEER_AUTH_HOSTNAMES=<its unique host>`, keeping `NB_AUTH_SECRET`.
   2. Then set `SigningKeyFile` in management (Signal must list the key too).
   3. Once all clients are on versions that send auth keys, switch relays to
      `NB_PEER_AUTH_REQUIRED=true` and remove `NB_AUTH_SECRET`; the two are
      mutually exclusive (`relay/cmd/root.go:72`).
   During a key rotation, list both public keys.

## Probes and monitoring

- **Readiness:** `GET :9000/health`. It checks the listeners, then dials the
  relay's own public `wss://` address and authenticates (`relay/healthcheck/`).
  That catches a broken certificate or DNS record, but depends on the load
  balancer path, so it is not used for liveness.
- **Liveness:** TCP on 443.
- **Metrics:** `:9090/metrics`. Alert on readiness failures per instance, on
  certificate expiry, and on connection counts dropping to zero in one region
  while others carry load.
- **Client side:** `netbird status -d` shows the relays a peer sees and which is
  connected; client logs show `chosen home Relay server: <url>`.

## Verification after rollout

1. From outside, per instance:
   `curl -sI https://relay-eu-0.relay.example.com/relay` answers (an upgrade
   error is expected for a plain request; a TLS or connection error is not).
2. `kubectl -n netbird-relay get pods` shows all ready; readiness proves the
   self-dial over the public address.
3. Restart management with the new list. On a test peer in each region,
   `netbird status -d` shows the full list and a home relay in that region.
4. Force relayed traffic between two test peers in different regions (block
   UDP between them) and confirm they connect and stay connected.
5. Delete one relay pod and confirm its peers move to another relay within the
   backoff window and their tunnels recover.

## Capacity and cost

- Egress is the dominant cost: relayed traffic leaves GCP once per direction.
  Measure how much traffic is relayed (`netbird status -d` shows relayed vs
  P2P) before sizing.
- Each pod adds one static IP and one NLB forwarding rule.
- Good direct connectivity (UDP allowed, STUN reachable) keeps most traffic P2P
  and off the relays.

## Reference: what NetBird Cloud does

Observed from `netbird status -d` on a client (v0.85.1) connected to NetBird
Cloud. These are hints about a working deployment, not documented behaviour.

```text
Management: Connected to https://api.netbird.io:443
Signal: Connected to https://signal.netbird.io:443
Relays:
  [stun:stun.netbird.io:443] is Available
  [stun:stun.netbird.io:5555] is Available
  [turns:turn.netbird.io:443?transport=tcp] is Available
  [rels://streamline-fi-hel1-2.relay.netbird.io:443] is Available via ws
  [rels://streamline-vl-icn-1.relay.netbird.io:443] is Available via ws
  [rels://streamline-us-nyc1-1.relay.netbird.io:443] is Available via ws
  [rels://streamline-fi-hel1-0.relay.netbird.io:443] is Available via ws
  [rels://streamline-es-mad1-0.relay.netbird.io:443] is Available via ws
  [rels://streamline-us-sjo1-0.relay.netbird.io:443] is Available via ws
  [rels://streamline-us-sjo1-1.relay.netbird.io:443] is Available via ws
```

What it confirms or suggests:

- **One host name per relay instance**, named
  `<prefix>-<country>-<city><n>-<index>.relay.<domain>`, with indexes up to at
  least 2 per location. This matches the unique-address rule above, and the
  StatefulSet naming here (`relay-eu-0`) can follow the same pattern, such as
  `relay-be-bru1-0` for a location-specific name.
- **Exactly 7 relays per client**, mixed across continents (Helsinki, Madrid,
  New York, San Jose, Seoul). That equals the client's 7 concurrent connection
  attempts (`picker.go:17`). The open-source management sends every peer the same
  full list (`token_mgr.go`: `Urls: m.relayCfg.Addresses`), so the cloud likely
  selects a per-client subset. Here, keeping the total list at 7 or fewer gets
  the same effect without code.
- **Several instances per city** (Helsinki 0 and 2, San Jose 0 and 1), so the
  same two-per-region redundancy used here.
- **"Available via ws"**: these clients reached the relays over WebSocket. QUIC
  is either not offered or not chosen by those relays; WebSocket over TCP 443 is
  the transport that always works through firewalls. QUIC stays worth offering,
  but do not depend on it.
- **STUN on UDP ports 443 and 5555 as well as 3478**: UDP 3478 is often
  blocked in corporate networks, so offering STUN on extra UDP ports raises the
  share of direct (P2P) connections. The embedded STUN accepts several ports
  (`NB_STUN_PORTS=3478,5555`); UDP 443 is taken by QUIC on the relay pods, so a
  separate STUN service would be needed to also use UDP 443.
- **TURN over TCP 443 is still listed** (`turns:`), for older clients without the
  NetBird relay. Current clients do not need it; skip coturn unless old clients
  must be supported.
- **Separate host names for management (`api.`) and Signal (`signal.`)**, so
  each can sit behind its own load balancer and scale or fail over on its own.

## Related limits

- Signal does not scale horizontally in this codebase: its cross-instance
  dispatcher only delivers to peers on the same process
  (`signal/server/signal.go:171` and the `signal-dispatcher` module). Run one
  Signal instance with fast restart; relays do not depend on Signal being in
  every region.
- Management runs as one active instance on Postgres with fast failover. Its
  peer update fan-out (`update_channel/updatechannel.go`) and global lock
  (`store/sql_store.go:124`) are per process, so a second active replica would
  leave peers on the other replica with stale network maps. Relays keep
  carrying traffic while management fails over.
