resource "google_compute_global_address" "lb" {
  name       = "netbird-lb"
  ip_version = "IPV4"
  depends_on = [google_project_service.apis]
}

resource "google_compute_managed_ssl_certificate" "netbird" {
  name = "netbird"

  managed {
    domains = [var.domain]
  }
}

locals {
  # protocol, named port, health check, timeout in seconds
  backends = {
    # gRPC (management, Signal, flow events). A bidirectional stream stays
    # open while data passes at least once per timeout; 86400s is the maximum.
    "netbird-grpc" = ["HTTP2", "nbtls", google_compute_health_check.core.id, 86400]
    # REST API, SCIM, embedded IdP, and the /ws-proxy WebSockets.
    "netbird-api"       = ["HTTPS", "nbtls", google_compute_health_check.core.id, 3600]
    "netbird-dashboard" = ["HTTP", "dash", google_compute_health_check.dashboard.id, 30]
  }
}

resource "google_compute_backend_service" "core" {
  for_each              = local.backends
  name                  = each.key
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = each.value[0]
  port_name             = each.value[1]
  health_checks         = [each.value[2]]
  timeout_sec           = each.value[3]

  backend {
    group           = google_compute_region_instance_group_manager.core.instance_group
    balancing_mode  = "UTILIZATION"
    max_utilization = 0.8
    capacity_scaler = 1
  }
}

resource "google_compute_url_map" "netbird" {
  name            = "netbird"
  default_service = google_compute_backend_service.core["netbird-dashboard"].id

  host_rule {
    hosts        = [var.domain]
    path_matcher = "netbird"
  }

  path_matcher {
    name            = "netbird"
    default_service = google_compute_backend_service.core["netbird-dashboard"].id

    path_rule {
      paths   = ["/api/*", "/oauth2/*", "/ws-proxy/*"]
      service = google_compute_backend_service.core["netbird-api"].id
    }
    path_rule {
      paths = [
        "/management.ManagementService/*",
        "/signalexchange.SignalExchange/*",
        "/flow.FlowService/*",
      ]
      service = google_compute_backend_service.core["netbird-grpc"].id
    }
  }
}

resource "google_compute_target_https_proxy" "netbird" {
  name             = "netbird"
  url_map          = google_compute_url_map.netbird.id
  ssl_certificates = [google_compute_managed_ssl_certificate.netbird.id]
}

resource "google_compute_global_forwarding_rule" "https" {
  name                  = "netbird-https"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  ip_address            = google_compute_global_address.lb.id
  port_range            = "443"
  target                = google_compute_target_https_proxy.netbird.id
}

# Plain http only redirects to https.
resource "google_compute_url_map" "redirect" {
  name = "netbird-redirect"

  default_url_redirect {
    https_redirect         = true
    redirect_response_code = "MOVED_PERMANENTLY_DEFAULT"
    strip_query            = false
  }
}

resource "google_compute_target_http_proxy" "redirect" {
  name    = "netbird-redirect"
  url_map = google_compute_url_map.redirect.id
}

resource "google_compute_global_forwarding_rule" "http" {
  name                  = "netbird-http"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  ip_address            = google_compute_global_address.lb.id
  port_range            = "80"
  target                = google_compute_target_http_proxy.redirect.id
}
