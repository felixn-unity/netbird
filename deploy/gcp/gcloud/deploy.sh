#!/bin/bash
# Creates the NetBird production stack on GCP with gcloud. See DEPLOY-GCP.md.
#
#   ./deploy.sh all              every step below, in order
#   ./deploy.sh <step> [...]     one or more steps
#   ./deploy.sh roll-core        replace the core VM (new image or config)
#   ./deploy.sh sas              print the VM service accounts, for firewall rules
#   ./deploy.sh ssh-access       grant SSH_ADMINS SSH access (part of all)
#   ./deploy.sh monitoring       uptime checks, once DNS and certificates work
#
# Steps skip resources that already exist, so a rerun continues where a
# failed run stopped. They do not update existing resources: change those
# by hand, or use the Terraform version.
set -euo pipefail
cd "$(dirname "$0")"

[ -f config.sh ] || {
    echo "copy config.example.sh to config.sh and edit it" >&2
    exit 1
}
# shellcheck source=config.example.sh
source config.sh

readonly VM_DIR=../vm
readonly NET=netbird
readonly CORE_SA="netbird-core@${PROJECT}.iam.gserviceaccount.com"
readonly MANAGE_FIREWALL="${MANAGE_FIREWALL:-true}"
readonly SSH_VIA_IAP="${SSH_VIA_IAP:-true}"
readonly SSH_ALLOWED_RANGES="${SSH_ALLOWED_RANGES:-}"
readonly SSH_ADMINS="${SSH_ADMINS:-}"
readonly REGISTRY="${REGION}-docker.pkg.dev/${PROJECT}/netbird"
readonly SERVER_IMAGE="${REGISTRY}/server:${SERVER_TAG}"
readonly SQL_INSTANCE=netbird-pg
readonly LB_RANGES="130.211.0.0/22,35.191.0.0/16"
readonly IAP_RANGE="35.235.240.0/20"

gc() { gcloud --project "$PROJECT" --quiet "$@"; }
have() { gc "$@" >/dev/null 2>&1; }
log() { printf '\n== %s\n' "$*"; }

# Each relay has its own service account, nb-<name>, so firewall rules and
# IAM can name a single relay.
relay_sa() { echo "nb-${1}@${PROJECT}.iam.gserviceaccount.com"; }
relay_names() {
    local r
    for r in "${RELAYS[@]}"; do echo "${r%%:*}"; done
}
relay_sas() {
    local name
    for name in $(relay_names); do relay_sa "$name"; done
}
join_comma() { paste -sd, -; }

step_apis() {
    log "enable APIs"
    gc services enable compute.googleapis.com sqladmin.googleapis.com \
        servicenetworking.googleapis.com secretmanager.googleapis.com \
        artifactregistry.googleapis.com iap.googleapis.com \
        logging.googleapis.com monitoring.googleapis.com
}

step_iam() {
    log "service accounts"
    have iam service-accounts describe "$CORE_SA" ||
        gc iam service-accounts create netbird-core --display-name "NetBird core VM"
    local name sa role
    for name in $(relay_names); do
        have iam service-accounts describe "$(relay_sa "$name")" ||
            gc iam service-accounts create "nb-${name}" --display-name "NetBird relay ${name}"
    done
    for sa in "$CORE_SA" $(relay_sas); do
        for role in roles/logging.logWriter roles/monitoring.metricWriter; do
            gc projects add-iam-policy-binding "$PROJECT" --member "serviceAccount:$sa" \
                --role "$role" --condition None >/dev/null
        done
    done
}

step_network() {
    log "VPC, subnets, NAT, firewall"
    have compute networks describe "$NET" ||
        gc compute networks create "$NET" --subnet-mode custom
    have compute networks subnets describe netbird-core --region "$REGION" ||
        gc compute networks subnets create netbird-core --network "$NET" \
            --region "$REGION" --range 10.10.0.0/24 --enable-private-ip-google-access

    # Cloud SQL private IP: a peering range for Google's service network.
    have compute addresses describe netbird-sql-range --global ||
        gc compute addresses create netbird-sql-range --global --purpose VPC_PEERING \
            --prefix-length 20 --network "$NET"
    gc services vpc-peerings connect --service servicenetworking.googleapis.com \
        --ranges netbird-sql-range --network "$NET" 2>/dev/null ||
        echo "peering exists"

    # The core VM has no public IP; it reaches Okta, image registries and
    # streaming endpoints through NAT.
    have compute routers describe netbird-core --region "$REGION" ||
        gc compute routers create netbird-core --network "$NET" --region "$REGION"
    have compute routers nats describe netbird-core --router netbird-core --region "$REGION" ||
        gc compute routers nats create netbird-core --router netbird-core --region "$REGION" \
            --auto-allocate-nat-external-ips --nat-all-subnet-ip-ranges

    step_firewall
}

# Rules target service accounts, not network tags. With MANAGE_FIREWALL=false
# a central firewall repository owns them; ./deploy.sh sas prints the targets.
step_firewall() {
    if [ "$MANAGE_FIREWALL" != true ]; then
        log "firewall rules skipped (MANAGE_FIREWALL=$MANAGE_FIREWALL)"
        return
    fi
    log "firewall"
    local relays
    relays="$(relay_sas | join_comma)"
    have compute firewall-rules describe netbird-allow-lb ||
        gc compute firewall-rules create netbird-allow-lb --network "$NET" \
            --direction INGRESS --source-ranges "$LB_RANGES" \
            --target-service-accounts "$CORE_SA" --allow tcp:443,tcp:8080
    # IAP: Google's TCP forwarding proxy. Every SSH session is authenticated
    # as a Google identity and authorized by IAM (step ssh-access).
    if [ "$SSH_VIA_IAP" = true ]; then
        have compute firewall-rules describe netbird-allow-iap-ssh ||
            gc compute firewall-rules create netbird-allow-iap-ssh --network "$NET" \
                --direction INGRESS --source-ranges "$IAP_RANGE" \
                --target-service-accounts "${CORE_SA},${relays}" --allow tcp:22
    fi
    # Direct SSH to the relays' public IPs, from allowlisted ranges only. The
    # core VM has no public IP, so it is reachable through IAP only.
    if [ -n "$SSH_ALLOWED_RANGES" ]; then
        have compute firewall-rules describe netbird-allow-ssh ||
            gc compute firewall-rules create netbird-allow-ssh --network "$NET" \
                --direction INGRESS --source-ranges "$SSH_ALLOWED_RANGES" \
                --target-service-accounts "$relays" --allow tcp:22
    fi
    have compute firewall-rules describe netbird-allow-relay ||
        gc compute firewall-rules create netbird-allow-relay --network "$NET" \
            --direction INGRESS --source-ranges 0.0.0.0/0 \
            --target-service-accounts "$relays" --allow tcp:443,udp:443,udp:3478
}

check_ssh_ranges() {
    local r
    for r in ${SSH_ALLOWED_RANGES//,/ }; do
        case "$r" in
        0.0.0.0/0 | ::/0 | */0)
            echo "SSH_ALLOWED_RANGES must not include $r: list specific ranges" >&2
            exit 2
            ;;
        esac
    done
}

# ssh-access lets the SSH_ADMINS members open SSH sessions: IAP tunnel access
# and OS Login with sudo. Nobody else can, even from an allowlisted range.
step_ssh_access() {
    log "SSH access"
    if [ -z "$SSH_ADMINS" ]; then
        echo "SSH_ADMINS is empty: no one is granted SSH access"
        return
    fi
    local member role
    for member in ${SSH_ADMINS//,/ }; do
        for role in roles/iap.tunnelResourceAccessor roles/compute.osAdminLogin \
            roles/compute.viewer; do
            gc projects add-iam-policy-binding "$PROJECT" --member "$member" \
                --role "$role" --condition None >/dev/null
        done
    done
}

# monitoring creates uptime checks. Run it after the DNS records exist and
# the certificates are issued; add alert policies in Cloud Monitoring.
step_monitoring() {
    log "uptime checks"
    uptime_check netbird-api --protocol https --path /api/instance --period 1 \
        --status-codes 200 --resource-labels "host=${DOMAIN},project_id=${PROJECT}"
    local name
    for name in $(relay_names); do
        uptime_check "netbird-${name}" --protocol tcp --port 443 --period 5 \
            --resource-labels "host=${name}.${RELAY_DOMAIN},project_id=${PROJECT}"
    done
}

uptime_check() {
    local name="$1"
    shift
    if [ -n "$(gc monitoring uptime list-configs --filter "displayName=${name}" --format 'value(name)')" ]; then
        return
    fi
    gc monitoring uptime create "$name" --resource-type uptime-url "$@" >/dev/null
    echo "created $name"
}

step_sas() {
    log "service accounts for firewall rules"
    echo "core: $CORE_SA"
    local name
    for name in $(relay_names); do echo "${name}: $(relay_sa "$name")"; done
}

step_sql() {
    log "Cloud SQL"
    if ! have sql instances describe "$SQL_INSTANCE"; then
        gc sql instances create "$SQL_INSTANCE" --database-version POSTGRES_16 \
            --edition enterprise --tier "$SQL_TIER" --region "$REGION" \
            --availability-type REGIONAL \
            --network "projects/${PROJECT}/global/networks/${NET}" --no-assign-ip \
            --ssl-mode ENCRYPTED_ONLY \
            --storage-type SSD --storage-size 20 --storage-auto-increase \
            --backup-start-time 02:00 --enable-point-in-time-recovery \
            --retained-backups-count 14 --deletion-protection
    fi
    local db
    for db in netbird netbird_events netbird_auth; do
        have sql databases describe "$db" --instance "$SQL_INSTANCE" ||
            gc sql databases create "$db" --instance "$SQL_INSTANCE"
    done
    if ! have sql users describe netbird --instance "$SQL_INSTANCE"; then
        gc sql users create netbird --instance "$SQL_INSTANCE" \
            --password "$(secret_value netbird-db-password)"
    fi
}

# new_secret creates a secret from stdin unless it exists.
new_secret() {
    have secrets describe "$1" && return
    gc secrets create "$1" --replication-policy automatic --data-file -
}
secret_value() { gc secrets versions access latest --secret "$1"; }
grant_secret() {
    gc secrets add-iam-policy-binding "$1" --member "serviceAccount:$2" \
        --role roles/secretmanager.secretAccessor --condition None >/dev/null
}

step_secrets() {
    log "secrets"
    openssl rand -hex 24 | tr -d '\n' | new_secret netbird-db-password
    openssl rand -base64 32 | tr -d '\n' | new_secret netbird-datastore-enc-key
    openssl rand -hex 24 | tr -d '\n' | new_secret netbird-relay-auth-secret
    openssl rand -hex 16 | tr -d '\n' | new_secret netbird-session-cookie-key
    openssl rand -hex 32 | tr -d '\n' | new_secret netbird-traffic-events-secret
    # The SCIM token goes into Okta; the server only needs its hash. The core
    # VM can read the hash, never the token.
    printf 'nbscim_%s' "$(openssl rand -hex 32)" | new_secret netbird-scim-token
    if ! have secrets describe netbird-scim-token-sha256; then
        secret_value netbird-scim-token | openssl dgst -sha256 -r | cut -d' ' -f1 | tr -d '\n' |
            new_secret netbird-scim-token-sha256
    fi
    local s
    for s in db-password datastore-enc-key relay-auth-secret session-cookie-key \
        traffic-events-secret scim-token-sha256; do
        grant_secret "netbird-$s" "$CORE_SA"
    done
    local sa
    for sa in $(relay_sas); do
        grant_secret netbird-relay-auth-secret "$sa"
    done
}

step_registry() {
    log "Artifact Registry"
    have artifacts repositories describe netbird --location "$REGION" ||
        gc artifacts repositories create netbird --repository-format docker \
            --location "$REGION" --description "NetBird fork images"
    gc artifacts repositories add-iam-policy-binding netbird --location "$REGION" \
        --member "serviceAccount:$CORE_SA" --role roles/artifactregistry.reader >/dev/null
}

step_image() {
    log "build and push $SERVER_IMAGE"
    gcloud auth configure-docker "${REGION}-docker.pkg.dev" --quiet
    docker buildx build --platform linux/amd64 -f ../../../combined/Dockerfile.multistage \
        -t "$SERVER_IMAGE" --push ../../..
}

relay_urls() {
    local r urls="" stuns="" seen=" "
    for r in "${RELAYS[@]}"; do
        IFS=: read -r name region _ <<<"$r"
        urls+="rels://${name}.${RELAY_DOMAIN}:443,"
        # One STUN server per region is enough.
        if [[ "$seen" != *" $region "* ]]; then
            stuns+="stun:${name}.${RELAY_DOMAIN}:3478,"
            seen+="$region "
        fi
    done
    RELAY_URLS="${urls%,}"
    STUN_URLS="${stuns%,}"
}

# A regional MIG needs a fixed max-unavailable of 0 or at least its zone count.
core_zone_count() { tr ',' '\n' <<<"$CORE_ZONES" | grep -c .; }

core_template_name() { echo "netbird-core-$(date -u +%Y%m%d-%H%M%S)"; }

create_core_template() {
    local name="$1" db_host
    db_host="$(gc sql instances describe "$SQL_INSTANCE" --format 'value(ipAddresses[0].ipAddress)')"
    relay_urls
    # ^|^ switches the metadata separator to |, since the lists contain commas.
    gc compute instance-templates create "$name" \
        --machine-type "$CORE_MACHINE" --region "$REGION" \
        --network "$NET" --subnet netbird-core --no-address \
        --service-account "$CORE_SA" --scopes cloud-platform \
        --image-family ubuntu-2404-lts-amd64 --image-project ubuntu-os-cloud \
        --boot-disk-size 30GB --boot-disk-type pd-balanced \
        --shielded-secure-boot --shielded-vtpm --shielded-integrity-monitoring \
        --metadata-from-file "startup-script=${VM_DIR}/core-startup.sh" \
        --metadata "^|^netbird-domain=${DOMAIN}|netbird-server-image=${SERVER_IMAGE}|netbird-dashboard-image=${DASHBOARD_IMAGE}|netbird-relays=${RELAY_URLS}|netbird-stuns=${STUN_URLS}|netbird-db-host=${db_host}|enable-oslogin=TRUE"
}

step_core() {
    log "core VM"
    have compute health-checks describe netbird-core-hc --global ||
        gc compute health-checks create https netbird-core-hc --global --port 443 \
            --request-path /api/instance --check-interval 10s --timeout 5s \
            --healthy-threshold 2 --unhealthy-threshold 3
    have compute health-checks describe netbird-dashboard-hc --global ||
        gc compute health-checks create http netbird-dashboard-hc --global --port 8080 \
            --request-path / --check-interval 10s --timeout 5s \
            --healthy-threshold 2 --unhealthy-threshold 3

    if have compute instance-groups managed describe netbird-core --region "$REGION"; then
        echo "netbird-core exists; use ./deploy.sh roll-core to replace the VM"
        return
    fi
    local tpl
    tpl="$(core_template_name)"
    create_core_template "$tpl"
    # Size 1, never more: two managements against one database split the
    # peers. No proactive redistribution, so the MIG never moves it on its own.
    gc compute instance-groups managed create netbird-core --region "$REGION" \
        --zones "$CORE_ZONES" \
        --size 1 --template "$tpl" --target-distribution-shape even \
        --instance-redistribution-type none \
        --health-check netbird-core-hc --initial-delay 300
    gc compute instance-groups set-named-ports netbird-core --region "$REGION" \
        --named-ports nbtls:443,dash:8080
}

# roll-core replaces the VM with a fresh template: new image tag, new relay
# list, or a changed startup script. Delete first, then create: there is a
# short outage, never two managements at once.
step_roll_core() {
    log "replace the core VM"
    local tpl
    tpl="$(core_template_name)"
    create_core_template "$tpl"
    gc compute instance-groups managed rolling-action start-update netbird-core \
        --region "$REGION" --version "template=$tpl" \
        --max-surge 0 --max-unavailable "$(core_zone_count)" --replacement-method recreate
}

step_lb() {
    log "global load balancer"
    have compute addresses describe netbird-lb --global ||
        gc compute addresses create netbird-lb --global --ip-version IPV4
    have compute ssl-certificates describe netbird --global ||
        gc compute ssl-certificates create netbird --global --domains "$DOMAIN"

    # gRPC (management, Signal, flow events): HTTP/2 to the VM. A
    # bidirectional stream stays open while data passes at least once per
    # timeout; 86400s is the maximum.
    backend netbird-grpc HTTP2 nbtls netbird-core-hc 86400
    # REST API, SCIM, embedded IdP, and the /ws-proxy WebSockets.
    backend netbird-api HTTPS nbtls netbird-core-hc 3600
    backend netbird-dashboard HTTP dash netbird-dashboard-hc 30

    if ! have compute url-maps describe netbird --global; then
        gc compute url-maps create netbird --global --default-service netbird-dashboard
        gc compute url-maps add-path-matcher netbird --global \
            --path-matcher-name netbird --default-service netbird-dashboard \
            --new-hosts "$DOMAIN" \
            --path-rules "/api/*=netbird-api,/oauth2/*=netbird-api,/ws-proxy/*=netbird-api,/management.ManagementService/*=netbird-grpc,/signalexchange.SignalExchange/*=netbird-grpc,/flow.FlowService/*=netbird-grpc"
    fi
    have compute target-https-proxies describe netbird --global ||
        gc compute target-https-proxies create netbird --global \
            --url-map netbird --ssl-certificates netbird
    have compute forwarding-rules describe netbird-https --global ||
        gc compute forwarding-rules create netbird-https --global \
            --load-balancing-scheme EXTERNAL_MANAGED --address netbird-lb \
            --target-https-proxy netbird --ports 443

    # Plain http only redirects to https.
    if ! have compute url-maps describe netbird-redirect --global; then
        gc compute url-maps import netbird-redirect --global --source /dev/stdin <<'YAML'
name: netbird-redirect
defaultUrlRedirect:
  httpsRedirect: true
  redirectResponseCode: MOVED_PERMANENTLY_DEFAULT
YAML
    fi
    have compute target-http-proxies describe netbird-redirect --global ||
        gc compute target-http-proxies create netbird-redirect --global --url-map netbird-redirect
    have compute forwarding-rules describe netbird-http --global ||
        gc compute forwarding-rules create netbird-http --global \
            --load-balancing-scheme EXTERNAL_MANAGED --address netbird-lb \
            --target-http-proxy netbird-redirect --ports 80
}

backend() {
    local name="$1" proto="$2" port="$3" hc="$4" timeout="$5"
    have compute backend-services describe "$name" --global && return
    gc compute backend-services create "$name" --global \
        --load-balancing-scheme EXTERNAL_MANAGED --protocol "$proto" \
        --port-name "$port" --health-checks "$hc" --timeout "$timeout"
    gc compute backend-services add-backend "$name" --global \
        --instance-group netbird-core --instance-group-region "$REGION" \
        --balancing-mode UTILIZATION --max-utilization 0.8
}

step_relays() {
    log "relays"
    local r name region zone idx=0 seen=" "
    for r in "${RELAYS[@]}"; do
        IFS=: read -r name region zone <<<"$r"
        if [[ "$seen" != *" $region "* ]]; then
            idx=$((idx + 1))
            seen+="$region "
            have compute networks subnets describe "netbird-relay-${region}" --region "$region" ||
                gc compute networks subnets create "netbird-relay-${region}" --network "$NET" \
                    --region "$region" --range "10.20.${idx}.0/24"
        fi
        have compute addresses describe "$name" --region "$region" ||
            gc compute addresses create "$name" --region "$region"
        have compute instances describe "$name" --zone "$zone" && continue
        gc compute instances create "$name" --zone "$zone" \
            --machine-type "$RELAY_MACHINE" \
            --network "$NET" --subnet "netbird-relay-${region}" \
            --address "$name" \
            --service-account "$(relay_sa "$name")" --scopes cloud-platform \
            --image-family ubuntu-2404-lts-amd64 --image-project ubuntu-os-cloud \
            --boot-disk-size 20GB --boot-disk-type pd-balanced \
            --shielded-secure-boot --shielded-vtpm --shielded-integrity-monitoring \
            --metadata-from-file "startup-script=${VM_DIR}/relay-startup.sh" \
            --metadata "netbird-relay-host=${name}.${RELAY_DOMAIN},netbird-relay-image=${RELAY_IMAGE},netbird-relay-le-email=${RELAY_LE_EMAIL},enable-oslogin=TRUE"
    done
}

# dns prints the records to create. Relays need theirs before they can get a
# certificate; the startup script retries on every reboot.
step_dns() {
    log "DNS records to create"
    printf '%-40s A  %s\n' "$DOMAIN" \
        "$(gc compute addresses describe netbird-lb --global --format 'value(address)')"
    local r name region
    for r in "${RELAYS[@]}"; do
        IFS=: read -r name region _ <<<"$r"
        printf '%-40s A  %s\n' "${name}.${RELAY_DOMAIN}" \
            "$(gc compute addresses describe "$name" --region "$region" --format 'value(address)')"
    done
}

run_step() {
    case "$1" in
    apis | iam | network | firewall | sas | secrets | sql | registry | image | core | lb | relays | dns | monitoring)
        "step_$1"
        ;;
    ssh-access) step_ssh_access ;;
    roll-core) step_roll_core ;;
    all)
        for s in apis iam network secrets sql registry image core lb relays dns; do
            "step_$s"
        done
        step_ssh_access
        ;;
    *)
        echo "unknown step: $1" >&2
        exit 2
        ;;
    esac
}

check_ssh_ranges
[ $# -gt 0 ] || set -- all
for s in "$@"; do
    run_step "$s"
done
