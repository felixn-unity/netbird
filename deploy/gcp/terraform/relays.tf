resource "google_compute_address" "relay" {
  for_each   = var.relays
  name       = each.key
  region     = each.value.region
  depends_on = [google_project_service.apis]
}

resource "google_compute_instance" "relay" {
  for_each     = var.relays
  name         = each.key
  zone         = each.value.zone
  machine_type = var.relay_machine_type

  boot_disk {
    initialize_params {
      image = "ubuntu-os-cloud/ubuntu-2404-lts-amd64"
      size  = 20
      type  = "pd-balanced"
    }
  }

  network_interface {
    subnetwork = google_compute_subnetwork.relay[each.value.region].id
    access_config {
      nat_ip = google_compute_address.relay[each.key].address
    }
  }

  service_account {
    email  = google_service_account.relay[each.key].email
    scopes = ["cloud-platform"]
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  metadata = {
    startup-script         = file("${path.module}/../vm/relay-startup.sh")
    enable-oslogin         = "TRUE"
    netbird-relay-host     = "${each.key}.${var.relay_domain}"
    netbird-relay-image    = var.relay_image
    netbird-relay-le-email = var.relay_le_email
  }

  # A new image or secret only needs a reboot, which reruns the startup
  # script; do not replace the VM and lose its certificate cache over it.
  allow_stopping_for_update = true

  # The firewall must be open before first boot, or the Let's Encrypt
  # challenge on 443 fails.
  depends_on = [
    google_secret_manager_secret_iam_member.relay,
    google_compute_firewall.relay,
  ]
}
