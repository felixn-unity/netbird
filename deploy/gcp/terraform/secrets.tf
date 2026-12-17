# Generated once and kept in Terraform state, which is why the state bucket
# must be locked down. Rotate by tainting the random resource and rolling the
# VMs; the datastore key must never change once data is encrypted with it.

resource "random_password" "db" {
  length  = 32
  special = false
}

resource "random_bytes" "datastore_key" {
  length = 32
}

resource "random_password" "relay_auth" {
  length  = 48
  special = false
}

resource "random_id" "session_cookie" {
  byte_length = 16
}

resource "random_id" "traffic_events" {
  byte_length = 32
}

resource "random_id" "scim_token" {
  byte_length = 32
}

locals {
  scim_token = "nbscim_${random_id.scim_token.hex}"

  # Secrets the core VM reads at boot. The SCIM token itself is not among
  # them: the server only needs its hash.
  core_secrets = {
    "db-password"           = random_password.db.result
    "datastore-enc-key"     = random_bytes.datastore_key.base64
    "relay-auth-secret"     = random_password.relay_auth.result
    "session-cookie-key"    = random_id.session_cookie.hex
    "traffic-events-secret" = random_id.traffic_events.hex
    "scim-token-sha256"     = sha256(local.scim_token)
  }
}

resource "google_secret_manager_secret" "core" {
  for_each  = local.core_secrets
  secret_id = "netbird-${each.key}"

  replication {
    auto {}
  }
  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret_version" "core" {
  for_each    = local.core_secrets
  secret      = google_secret_manager_secret.core[each.key].id
  secret_data = each.value
}

resource "google_secret_manager_secret_iam_member" "core" {
  for_each  = local.core_secrets
  secret_id = google_secret_manager_secret.core[each.key].id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.core.email}"
}

resource "google_secret_manager_secret_iam_member" "relay" {
  for_each  = google_service_account.relay
  secret_id = google_secret_manager_secret.core["relay-auth-secret"].id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${each.value.email}"
}

# For the Okta SCIM app. Read it with:
#   gcloud secrets versions access latest --secret netbird-scim-token
resource "google_secret_manager_secret" "scim_token" {
  secret_id = "netbird-scim-token"

  replication {
    auto {}
  }
  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret_version" "scim_token" {
  secret      = google_secret_manager_secret.scim_token.id
  secret_data = local.scim_token
}
