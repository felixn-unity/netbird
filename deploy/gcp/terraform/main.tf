locals {
  apis = [
    "compute.googleapis.com",
    "sqladmin.googleapis.com",
    "servicenetworking.googleapis.com",
    "secretmanager.googleapis.com",
    "artifactregistry.googleapis.com",
    "iap.googleapis.com",
    "logging.googleapis.com",
    "monitoring.googleapis.com",
  ]

  relay_regions = sort(distinct([for r in values(var.relays) : r.region]))

  # The first relay (by name) in each region doubles as its STUN server.
  stun_relays = [
    for region in local.relay_regions :
    sort([for name, r in var.relays : name if r.region == region])[0]
  ]

  relay_urls = [for name in sort(keys(var.relays)) : "rels://${name}.${var.relay_domain}:443"]
  stun_urls  = [for name in local.stun_relays : "stun:${name}.${var.relay_domain}:3478"]
}

resource "google_project_service" "apis" {
  for_each           = toset(local.apis)
  service            = each.value
  disable_on_destroy = false
}

resource "google_artifact_registry_repository" "netbird" {
  location      = var.region
  repository_id = "netbird"
  format        = "DOCKER"
  description   = "NetBird fork images"
  depends_on    = [google_project_service.apis]
}

resource "google_service_account" "core" {
  account_id   = "netbird-core"
  display_name = "NetBird core VM"
}

resource "google_service_account" "relay" {
  account_id   = "netbird-relay"
  display_name = "NetBird relay VMs"
}

resource "google_project_iam_member" "vm_logging" {
  for_each = {
    for pair in setproduct(["core", "relay"], ["roles/logging.logWriter", "roles/monitoring.metricWriter"]) :
    "${pair[0]}-${pair[1]}" => pair
  }
  project = var.project
  role    = each.value[1]
  member  = "serviceAccount:${each.value[0] == "core" ? google_service_account.core.email : google_service_account.relay.email}"
}

resource "google_artifact_registry_repository_iam_member" "core_reader" {
  location   = google_artifact_registry_repository.netbird.location
  repository = google_artifact_registry_repository.netbird.name
  role       = "roles/artifactregistry.reader"
  member     = "serviceAccount:${google_service_account.core.email}"
}
