resource "google_compute_network" "netbird" {
  name                    = "netbird"
  auto_create_subnetworks = false
  depends_on              = [google_project_service.apis]
}

resource "google_compute_subnetwork" "core" {
  name                     = "netbird-core"
  network                  = google_compute_network.netbird.id
  region                   = var.region
  ip_cidr_range            = "10.10.0.0/24"
  private_ip_google_access = true
}

resource "google_compute_subnetwork" "relay" {
  for_each      = { for i, region in local.relay_regions : region => i }
  name          = "netbird-relay-${each.key}"
  network       = google_compute_network.netbird.id
  region        = each.key
  ip_cidr_range = "10.20.${each.value + 1}.0/24"
}

# Cloud SQL private IP: a peering range for Google's service network.
resource "google_compute_global_address" "sql_range" {
  name          = "netbird-sql-range"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  prefix_length = 20
  network       = google_compute_network.netbird.id
}

resource "google_service_networking_connection" "sql" {
  network                 = google_compute_network.netbird.id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = [google_compute_global_address.sql_range.name]
}

# The core VM has no public IP; it reaches Okta, image registries and
# streaming endpoints through NAT.
resource "google_compute_router" "core" {
  name    = "netbird-core"
  network = google_compute_network.netbird.id
  region  = var.region
}

resource "google_compute_router_nat" "core" {
  name                               = "netbird-core"
  router                             = google_compute_router.core.name
  region                             = var.region
  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "LIST_OF_SUBNETWORKS"

  subnetwork {
    name                    = google_compute_subnetwork.core.id
    source_ip_ranges_to_nat = ["ALL_IP_RANGES"]
  }
}

# Rules target service accounts, not network tags. Set manage_firewall =
# false when a central firewall repository owns the rules; the outputs
# core_service_account and relay_service_accounts are what those rules need.
resource "google_compute_firewall" "lb" {
  count                   = var.manage_firewall ? 1 : 0
  name                    = "netbird-allow-lb"
  network                 = google_compute_network.netbird.id
  direction               = "INGRESS"
  source_ranges           = ["130.211.0.0/22", "35.191.0.0/16"]
  target_service_accounts = [google_service_account.core.email]

  allow {
    protocol = "tcp"
    ports    = ["443", "8080"]
  }
}

# IAP: Google's TCP forwarding proxy. Every SSH session is authenticated as a
# Google identity and authorized by IAM (var.ssh_admins).
resource "google_compute_firewall" "iap_ssh" {
  count                   = var.manage_firewall && var.ssh_via_iap ? 1 : 0
  name                    = "netbird-allow-iap-ssh"
  network                 = google_compute_network.netbird.id
  direction               = "INGRESS"
  source_ranges           = ["35.235.240.0/20"]
  target_service_accounts = values(local.vm_service_accounts)

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}

resource "google_compute_firewall" "relay" {
  count                   = var.manage_firewall ? 1 : 0
  name                    = "netbird-allow-relay"
  network                 = google_compute_network.netbird.id
  direction               = "INGRESS"
  source_ranges           = ["0.0.0.0/0"]
  target_service_accounts = [for sa in google_service_account.relay : sa.email]

  allow {
    protocol = "tcp"
    ports    = ["443"]
  }
  allow {
    protocol = "udp"
    ports    = ["443", "3478"]
  }
}

# Direct SSH to the relays' public IPs from allowlisted ranges. The core VM
# has no public IP, so it is reachable through IAP only.
resource "google_compute_firewall" "ssh" {
  count                   = var.manage_firewall && length(var.ssh_allowed_ranges) > 0 ? 1 : 0
  name                    = "netbird-allow-ssh"
  network                 = google_compute_network.netbird.id
  direction               = "INGRESS"
  source_ranges           = var.ssh_allowed_ranges
  target_service_accounts = [for sa in google_service_account.relay : sa.email]

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}
