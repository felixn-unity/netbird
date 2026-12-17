resource "google_compute_health_check" "core" {
  name                = "netbird-core-hc"
  check_interval_sec  = 10
  timeout_sec         = 5
  healthy_threshold   = 2
  unhealthy_threshold = 3

  https_health_check {
    port         = 443
    request_path = "/api/instance"
  }
}

resource "google_compute_health_check" "dashboard" {
  name                = "netbird-dashboard-hc"
  check_interval_sec  = 10
  timeout_sec         = 5
  healthy_threshold   = 2
  unhealthy_threshold = 3

  http_health_check {
    port         = 8080
    request_path = "/"
  }
}

resource "google_compute_instance_template" "core" {
  name_prefix  = "netbird-core-"
  machine_type = var.core_machine_type
  region       = var.region
  tags         = ["netbird-core"]

  disk {
    source_image = "ubuntu-os-cloud/ubuntu-2404-lts-amd64"
    disk_size_gb = 30
    disk_type    = "pd-balanced"
    boot         = true
    auto_delete  = true
  }

  network_interface {
    subnetwork = google_compute_subnetwork.core.id
  }

  service_account {
    email  = google_service_account.core.email
    scopes = ["cloud-platform"]
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  metadata = {
    startup-script          = file("${path.module}/../vm/core-startup.sh")
    enable-oslogin          = "TRUE"
    netbird-domain          = var.domain
    netbird-server-image    = var.server_image
    netbird-dashboard-image = var.dashboard_image
    netbird-relays          = join(",", local.relay_urls)
    netbird-stuns           = join(",", local.stun_urls)
    netbird-db-host         = google_sql_database_instance.netbird.private_ip_address
  }

  lifecycle {
    create_before_destroy = true
  }
}

# Size 1, never more: two managements against one database split the peers.
# A template change replaces the VM delete-first (max_surge 0), so a new image
# or relay list means a short outage, never two managements at once.
resource "google_compute_region_instance_group_manager" "core" {
  name                             = "netbird-core"
  region                           = var.region
  base_instance_name               = "netbird-core"
  target_size                      = 1
  distribution_policy_zones        = var.core_zones
  distribution_policy_target_shape = "EVEN"

  version {
    instance_template = google_compute_instance_template.core.self_link_unique
  }

  named_port {
    name = "nbtls"
    port = 443
  }
  named_port {
    name = "dash"
    port = 8080
  }

  auto_healing_policies {
    health_check      = google_compute_health_check.core.id
    initial_delay_sec = 300
  }

  update_policy {
    type                         = "PROACTIVE"
    minimal_action               = "REPLACE"
    replacement_method           = "RECREATE"
    instance_redistribution_type = "NONE"
    max_surge_fixed              = 0
    # A regional MIG needs 0 or at least its zone count here.
    max_unavailable_fixed = length(var.core_zones)
  }

  depends_on = [
    google_secret_manager_secret_iam_member.core,
    google_secret_manager_secret_version.core,
    google_sql_database.db,
    google_sql_user.netbird,
    google_compute_router_nat.core,
  ]
}
