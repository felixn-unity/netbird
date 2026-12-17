resource "google_sql_database_instance" "netbird" {
  name                = "netbird-pg"
  database_version    = "POSTGRES_16"
  region              = var.region
  deletion_protection = var.deletion_protection

  settings {
    tier              = var.sql_tier
    edition           = "ENTERPRISE"
    availability_type = "REGIONAL"
    disk_type         = "PD_SSD"
    disk_size         = 20
    disk_autoresize   = true

    ip_configuration {
      ipv4_enabled    = false
      private_network = google_compute_network.netbird.id
      ssl_mode        = "ENCRYPTED_ONLY"
    }

    backup_configuration {
      enabled                        = true
      start_time                     = "02:00"
      point_in_time_recovery_enabled = true

      backup_retention_settings {
        retained_backups = 14
      }
    }
  }

  depends_on = [google_service_networking_connection.sql]
}

# One database per store, so their tables cannot collide.
resource "google_sql_database" "db" {
  for_each = toset(["netbird", "netbird_events", "netbird_auth"])
  name     = each.value
  instance = google_sql_database_instance.netbird.name
}

resource "google_sql_user" "netbird" {
  name     = "netbird"
  instance = google_sql_database_instance.netbird.name
  password = random_password.db.result
}
