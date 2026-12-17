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

output "core_service_account" {
  description = "Target service account for firewall rules to the core VM."
  value       = google_service_account.core.email
}

output "relay_service_accounts" {
  description = "Target service account of each relay VM, for firewall rules."
  value       = { for name, sa in google_service_account.relay : name => sa.email }
}
