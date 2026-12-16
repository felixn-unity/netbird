#!/bin/bash
# Renders config.yaml from .env and starts the local stack.
# Pass service names to rebuild and restart only those, e.g. ./up.sh netbird-server
set -euo pipefail
cd "$(dirname "$0")"

[ -f .env ] || cp .env.example .env

set_if_empty() {
    local key="$1" value="$2"
    if grep -qE "^${key}=$" .env; then
        sed -i.bak "s|^${key}=$|${key}=${value}|" .env && rm -f .env.bak
    fi
}
set_if_empty DATASTORE_ENC_KEY "$(openssl rand -base64 32)"
set_if_empty RELAY_AUTH_SECRET "$(openssl rand -hex 24)"
set_if_empty SESSION_COOKIE_KEY "$(openssl rand -hex 16)"
grep -qE '^SCIM_TOKEN=' .env || echo 'SCIM_TOKEN=' >> .env
set_if_empty SCIM_TOKEN "nbscim_$(openssl rand -hex 32)"
grep -qE '^TRAFFIC_EVENTS_SECRET=' .env || echo 'TRAFFIC_EVENTS_SECRET=' >> .env
set_if_empty TRAFFIC_EVENTS_SECRET "$(openssl rand -hex 32)"

set -a
# shellcheck disable=SC1091
source .env
set +a

# Only the hash reaches the server; the token itself stays in .env.
SCIM_TOKEN_SHA256="$(printf '%s' "$SCIM_TOKEN" | shasum -a 256 | cut -d' ' -f1)"
export SCIM_TOKEN_SHA256

python3 -I -c 'import os,sys; sys.stdout.write(os.path.expandvars(open("config.yaml.tmpl").read()))' > config.yaml
if grep -q '\${' config.yaml; then
    echo "config.yaml has unrendered variables" >&2
    exit 1
fi
mkdir -p data

# EXPOSE_IP publishes the stack on one more host address, such as this host's
# NetBird interface IP for a reverse proxy. Never 0.0.0.0.
if [ -n "${EXPOSE_IP:-}" ]; then
    if [ "$EXPOSE_IP" = "0.0.0.0" ]; then
        echo "EXPOSE_IP=0.0.0.0 would publish the stack on every interface; use a specific IP" >&2
        exit 1
    fi
    cat > docker-compose.override.yml <<YAML
services:
  caddy:
    ports:
      - "${EXPOSE_IP}:${HTTP_PORT}:80"
YAML
else
    rm -f docker-compose.override.yml
fi

docker compose up -d --build "$@"
echo
echo "NetBird: http://localhost:${HTTP_PORT}"
echo "SCIM:    http://localhost:${HTTP_PORT}/api/scim/v2 (bearer token: SCIM_TOKEN in $(pwd)/.env)"
echo "Logs:    docker compose -f $(pwd)/docker-compose.yml logs -f netbird-server"
