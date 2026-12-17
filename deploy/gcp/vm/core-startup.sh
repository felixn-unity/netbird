#!/bin/bash
# Startup script for the NetBird core VM: the combined server (management,
# Signal, SCIM, traffic events, event streaming) and the dashboard.
#
# Settings come from instance metadata, secrets from Secret Manager. Nothing on
# the VM's disk matters: every store lives in Cloud SQL, so a recreated VM
# renders the same config and carries on. Runs on every boot.
set -euo pipefail

export PATH="$PATH:/snap/bin"
readonly ETC=/etc/netbird
readonly MD=http://metadata.google.internal/computeMetadata/v1

md() { curl -fsS -H 'Metadata-Flavor: Google' "$MD/instance/attributes/$1"; }
md_or() { md "$1" 2>/dev/null || printf '%s' "$2"; }
secret() { gcloud secrets versions access latest --secret="$1" --quiet; }

# yaml_list "a,b" "    - " renders one indented YAML list item per value.
yaml_list() {
    local IFS=','
    for v in $1; do
        printf '%s"%s"\n' "$2" "$v"
    done
}

stun_list() {
    local IFS=','
    for v in $1; do
        printf '    - uri: "%s"\n      proto: "udp"\n' "$v"
    done
}

# render_config prints config.yaml from the variables load_settings sets.
render_config() {
    local dsn_base="postgres://${DB_USER}:${DB_PASSWORD}@${DB_HOST}:5432"
    cat <<EOF
server:
  listenAddress: ":443"
  exposedAddress: "https://${DOMAIN}:443"
  healthcheckAddress: "127.0.0.1:9000"
  metricsPort: 9090
  logLevel: "${LOG_LEVEL}"
  logFile: "console"
  dataDir: "/var/lib/netbird"
  disableAnonymousMetrics: true
  authSecret: "${RELAY_AUTH_SECRET}"

  # The load balancer terminates the public certificate. This one only
  # encrypts the hop from the load balancer, which does not verify it.
  tls:
    certFile: "/etc/netbird/tls/tls.crt"
    keyFile: "/etc/netbird/tls/tls.key"

  # Standalone relays. Listing them turns the built-in relay off; listing
  # STUN servers turns the built-in STUN off (see RELAYS.md).
  relays:
    addresses:
$(yaml_list "$RELAYS" "      - ")
    credentialsTTL: "24h"
    secret: "${RELAY_AUTH_SECRET}"
  stuns:
$(stun_list "$STUNS")

  auth:
    issuer: "https://${DOMAIN}/oauth2"
    signKeyRefreshEnabled: true
    sessionCookieEncryptionKey: "${SESSION_COOKIE_KEY}"
    dashboardRedirectURIs:
      - "https://${DOMAIN}/nb-auth"
      - "https://${DOMAIN}/nb-silent-auth"
    cliRedirectURIs:
      - "http://localhost:53000/"

  # One database per store, so their tables cannot collide. Traffic events and
  # access logs follow the main store.
  store:
    engine: "postgres"
    dsn: "${dsn_base}/netbird?sslmode=require"
    encryptionKey: "${DATASTORE_ENC_KEY}"
  activityStore:
    engine: "postgres"
    dsn: "${dsn_base}/netbird_events?sslmode=require"
  authStore:
    engine: "postgres"
    dsn: "${dsn_base}/netbird_auth?sslmode=require"
EOF
}

render_server_env() {
    cat <<EOF
NB_SCIM_TOKEN_SHA256=${SCIM_TOKEN_SHA256}
NB_TRAFFIC_EVENTS_URL=https://${DOMAIN}
NB_TRAFFIC_EVENTS_SECRET=${TRAFFIC_EVENTS_SECRET}
EOF
}

render_compose() {
    cat <<EOF
services:
  netbird-server:
    image: ${SERVER_IMAGE}
    restart: unless-stopped
    ports:
      - "443:443"
    volumes:
      - /var/lib/netbird:/var/lib/netbird
      - ${ETC}/config.yaml:/etc/netbird/config.yaml:ro
      - ${ETC}/tls:/etc/netbird/tls:ro
    env_file: ${ETC}/server.env
    command: ["--config", "/etc/netbird/config.yaml"]
    logging: &logging
      driver: json-file
      options: {max-size: "50m", max-file: "5"}

  dashboard:
    image: ${DASHBOARD_IMAGE}
    restart: unless-stopped
    ports:
      - "8080:80"
    environment:
      - NETBIRD_MGMT_API_ENDPOINT=https://${DOMAIN}
      - NETBIRD_MGMT_GRPC_API_ENDPOINT=https://${DOMAIN}
      - AUTH_AUDIENCE=netbird-dashboard
      - AUTH_CLIENT_ID=netbird-dashboard
      - AUTH_CLIENT_SECRET=
      - AUTH_AUTHORITY=https://${DOMAIN}/oauth2
      - USE_AUTH0=false
      - AUTH_SUPPORTED_SCOPES=openid profile email groups
      - AUTH_REDIRECT_URI=/nb-auth
      - AUTH_SILENT_REDIRECT_URI=/nb-silent-auth
      - LETSENCRYPT_DOMAIN=none
      - NETBIRD_LICENSED=true
    logging: *logging
EOF
}

load_settings() {
    DOMAIN="$(md netbird-domain)"
    SERVER_IMAGE="$(md netbird-server-image)"
    DASHBOARD_IMAGE="$(md netbird-dashboard-image)"
    RELAYS="$(md netbird-relays)"
    STUNS="$(md netbird-stuns)"
    DB_HOST="$(md netbird-db-host)"
    DB_USER="$(md_or netbird-db-user netbird)"
    LOG_LEVEL="$(md_or netbird-log-level info)"
    local p
    p="$(md_or netbird-secret-prefix netbird-)"
    DB_PASSWORD="$(secret "${p}db-password")"
    DATASTORE_ENC_KEY="$(secret "${p}datastore-enc-key")"
    RELAY_AUTH_SECRET="$(secret "${p}relay-auth-secret")"
    SESSION_COOKIE_KEY="$(secret "${p}session-cookie-key")"
    SCIM_TOKEN_SHA256="$(secret "${p}scim-token-sha256")"
    TRAFFIC_EVENTS_SECRET="$(secret "${p}traffic-events-secret")"
}

install_docker() {
    command -v docker >/dev/null && docker compose version >/dev/null 2>&1 && return
    apt-get update -q
    DEBIAN_FRONTEND=noninteractive apt-get install -yq docker.io docker-compose-v2
    systemctl enable --now docker
}

ensure_backend_cert() {
    install -d -m 700 "$ETC/tls"
    [ -s "$ETC/tls/tls.crt" ] && return
    openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -subj "/CN=netbird-backend" \
        -keyout "$ETC/tls/tls.key" -out "$ETC/tls/tls.crt" 2>/dev/null
    chmod 600 "$ETC/tls/tls.key"
}

registry_login() {
    local host="${SERVER_IMAGE%%/*}"
    case "$host" in
    *.pkg.dev | gcr.io | *.gcr.io)
        gcloud auth print-access-token --quiet |
            docker login -u oauth2accesstoken --password-stdin "https://$host" >/dev/null
        ;;
    esac
}

main() {
    install_docker
    load_settings
    install -d -m 700 "$ETC" /var/lib/netbird
    ensure_backend_cert
    umask 077
    render_config >"$ETC/config.yaml"
    render_server_env >"$ETC/server.env"
    render_compose >"$ETC/docker-compose.yml"
    registry_login
    docker compose -f "$ETC/docker-compose.yml" pull -q
    docker compose -f "$ETC/docker-compose.yml" up -d --remove-orphans
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
