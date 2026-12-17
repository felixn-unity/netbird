# Copy to config.sh and edit. config.sh is gitignored; it holds no secrets.

PROJECT="my-netbird-project"
REGION="europe-west1"                 # core VM, Cloud SQL, Artifact Registry
CORE_ZONES="europe-west1-b,europe-west1-c,europe-west1-d"   # zones the core VM may use
DOMAIN="netbird.example.com"          # dashboard, API, management, Signal, SCIM
RELAY_DOMAIN="relay.example.com"      # relays get <name>.${RELAY_DOMAIN}

# The fork's server image tag. ./deploy.sh image builds and pushes it.
SERVER_TAG="v0.85.0-fork1"
# Upstream images, pinned so a recreated VM never upgrades by surprise.
# Keep the relay at the version the fork is based on.
DASHBOARD_IMAGE="netbirdio/dashboard:v2.102.1"   # pinned: the licensed stubs match this build
RELAY_IMAGE="netbirdio/relay:0.85.0"

CORE_MACHINE="e2-standard-4"         # e2-standard-8 for ~5,000 peers, see DEPLOY-GCP.md
SQL_TIER="db-custom-2-7680"           # 2 vCPU, 7.5 GB
RELAY_MACHINE="e2-standard-2"

# One entry per relay: name:region:zone. Keep the list at 7 or fewer. Names are
# lowercase letters, digits and dashes, at most 27 characters: each becomes a
# VM, a DNS label and a service account nb-<name>.
RELAYS=(
    "relay-eu-0:europe-west1:europe-west1-b"
    "relay-eu-1:europe-west1:europe-west1-c"
    "relay-us-0:us-central1:us-central1-a"
    "relay-us-1:us-central1:us-central1-b"
    "relay-ap-0:asia-southeast1:asia-southeast1-a"
    "relay-ap-1:asia-southeast1:asia-southeast1-b"
)

# Optional: contact address for Let's Encrypt expiry notices on relays.
RELAY_LE_EMAIL=""

# false when a central firewall repository owns the rules; ./deploy.sh sas
# prints the service accounts they target.
MANAGE_FIREWALL=true
