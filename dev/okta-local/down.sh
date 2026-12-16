#!/bin/bash
# Stops the stack. Pass --wipe to also delete the management data directory.
set -euo pipefail
cd "$(dirname "$0")"
docker compose down
if [ "${1:-}" = "--wipe" ]; then
    rm -rf data
    echo "Deleted data/"
fi
