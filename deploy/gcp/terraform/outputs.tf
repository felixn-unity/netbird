output "dns_records" {
  description = "A records to create. Relays need theirs before they can get a certificate."
  value = merge(
    { (var.domain) = google_compute_global_address.lb.address },
    { for name, a in google_compute_address.relay : "${name}.${var.relay_domain}" => a.address },
  )
}

output "relay_urls" {
  description = "Relay list the core hands to peers."
  value       = local.relay_urls
}

output "stun_urls" {
  value = local.stun_urls
}

output "server_image_repository" {
  description = "Push the fork's server image here."
  value       = "${var.region}-docker.pkg.dev/${var.project}/${google_artifact_registry_repository.netbird.repository_id}"
}
