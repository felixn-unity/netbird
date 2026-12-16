#!/bin/bash
# Renders management.json from .env and starts the local stack.
set -euo pipefail
cd "$(dirname "$0")"

if [ ! -f .env ]; then
    cp .env.example .env
    echo "Created .env from .env.example. Fill in the Okta values and rerun." >&2
    exit 1
fi

set_if_empty() {
    local key="$1" value="$2"
    if grep -qE "^${key}=$" .env; then
        sed -i.bak "s|^${key}=$|${key}=${value}|" .env && rm -f .env.bak
    fi
}
set_if_empty DATASTORE_ENC_KEY "$(openssl rand -base64 32)"
set_if_empty RELAY_AUTH_SECRET "$(openssl rand -hex 24)"

set -a
# shellcheck disable=SC1091
source .env
set +a

for v in OKTA_ORG_URL OKTA_SPA_CLIENT_ID OKTA_CLI_CLIENT_ID; do
    if [ -z "${!v:-}" ]; then
        echo "$v is empty in .env" >&2
        exit 1
    fi
done

python3 -I -c 'import os,sys; sys.stdout.write(os.path.expandvars(open("management.json.tmpl").read()))' > management.json
python3 -I -c 'import json; json.load(open("management.json"))'
mkdir -p data/management

docker compose up -d --build "$@"
echo
echo "Dashboard:  http://localhost:${DASHBOARD_PORT}"
echo "Management: http://localhost:${MGMT_PORT}"
echo "Logs:       docker compose -f $(pwd)/docker-compose.yml logs -f management"
