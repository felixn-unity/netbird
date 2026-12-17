#!/bin/bash
# Startup script for a NetBird relay VM: the relay with embedded STUN, on the
# VM's own static public IP. It gets its certificate from Let's Encrypt over
# TLS-ALPN on 443, so the DNS record must point at the VM before first start.
# Runs on every boot and recreates the container, which picks up a rotated
# secret or a new image.
#
# Works on Debian or Ubuntu (it installs Docker with apt when missing), or any
# host with Docker already installed. Outside GCP, set the NB_RELAY_* variables
# in the environment instead of instance metadata (see DEPLOY-GCP.md).
set -euo pipefail

export PATH="$PATH:/snap/bin"
readonly MD=http://metadata.google.internal/computeMetadata/v1
readonly DATA=/var/lib/netbird-relay

md() { curl -fsS -H 'Metadata-Flavor: Google' "$MD/instance/attributes/$1"; }
md_or() { md "$1" 2>/dev/null || printf '%s' "$2"; }

load_settings() {
    if [ -n "${NB_RELAY_HOST:-}" ]; then
        HOST="$NB_RELAY_HOST"
        IMAGE="${NB_RELAY_IMAGE:?NB_RELAY_IMAGE is required}"
        AUTH_SECRET="${NB_RELAY_AUTH_SECRET:?NB_RELAY_AUTH_SECRET is required}"
        LE_EMAIL="${NB_RELAY_LE_EMAIL:-}"
        return
    fi
    HOST="$(md netbird-relay-host)"
    IMAGE="$(md netbird-relay-image)"
    LE_EMAIL="$(md_or netbird-relay-le-email "")"
    local p
    p="$(md_or netbird-secret-prefix netbird-)"
    AUTH_SECRET="$(gcloud secrets versions access latest --secret="${p}relay-auth-secret" --quiet)"
}

install_docker() {
    command -v docker >/dev/null && return
    apt-get update -q
    DEBIAN_FRONTEND=noninteractive apt-get install -yq docker.io
    systemctl enable --now docker
}

main() {
    install_docker
    load_settings
    install -d -m 700 "$DATA"
    umask 077
    cat >"$DATA/relay.env" <<EOF
NB_LISTEN_ADDRESS=:443
NB_EXPOSED_ADDRESS=rels://${HOST}:443
NB_LETSENCRYPT_DOMAINS=${HOST}
NB_LETSENCRYPT_DATA_DIR=/data
NB_LETSENCRYPT_EMAIL=${LE_EMAIL}
NB_AUTH_SECRET=${AUTH_SECRET}
NB_ENABLE_STUN=true
NB_STUN_PORTS=3478
NB_HEALTH_LISTEN_ADDRESS=127.0.0.1:9000
NB_LOG_LEVEL=info
EOF
    docker pull -q "$IMAGE"
    docker rm -f netbird-relay >/dev/null 2>&1 || true
    docker run -d --name netbird-relay --restart unless-stopped --network host \
        --env-file "$DATA/relay.env" -v "$DATA:/data" \
        --log-opt max-size=50m --log-opt max-file=5 \
        "$IMAGE"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
