variable "project" {
  description = "GCP project ID."
  type        = string
}

variable "region" {
  description = "Region for the core VM, Cloud SQL and Artifact Registry."
  type        = string
  default     = "europe-west1"
}

variable "core_zones" {
  description = "Zones the core VM may run in, all in var.region."
  type        = list(string)
  default     = ["europe-west1-b", "europe-west1-c", "europe-west1-d"]
}

variable "domain" {
  description = "Public host name for the dashboard, API, management, Signal and SCIM."
  type        = string
}

variable "relay_domain" {
  description = "Relays are reachable at <name>.<relay_domain>."
  type        = string
}

variable "server_image" {
  description = "The fork's combined server image, e.g. europe-west1-docker.pkg.dev/<project>/netbird/server:<tag>."
  type        = string
}

variable "dashboard_image" {
  description = "Dashboard image. Pinned: a recreated VM must not upgrade it by surprise, and the licensed stubs match this build."
  type        = string
  default     = "netbirdio/dashboard:v2.102.1"
}

variable "relay_image" {
  description = "Relay image, at the version the fork is based on."
  type        = string
  default     = "netbirdio/relay:0.85.0"
}

variable "core_machine_type" {
  type    = string
  default = "e2-standard-4"
}

variable "relay_machine_type" {
  type    = string
  default = "e2-standard-2"
}

variable "sql_tier" {
  description = "Cloud SQL tier (Enterprise edition)."
  type        = string
  default     = "db-custom-2-7680"
}

variable "relays" {
  description = "Relay VMs by name. Keep it at 7 or fewer; the first relay per region also serves as that region's STUN server in the client list."
  type = map(object({
    region = string
    zone   = string
  }))
  default = {
    "relay-eu-0" = { region = "europe-west1", zone = "europe-west1-b" }
    "relay-eu-1" = { region = "europe-west1", zone = "europe-west1-c" }
    "relay-us-0" = { region = "us-central1", zone = "us-central1-a" }
    "relay-us-1" = { region = "us-central1", zone = "us-central1-b" }
    "relay-ap-0" = { region = "asia-southeast1", zone = "asia-southeast1-a" }
    "relay-ap-1" = { region = "asia-southeast1", zone = "asia-southeast1-b" }
  }

  validation {
    condition     = alltrue([for name in keys(var.relays) : can(regex("^[a-z][-a-z0-9]{1,25}[a-z0-9]$", name))])
    error_message = "Relay names are lowercase letters, digits and dashes, 3 to 27 characters; each becomes a VM, a DNS label and a service account nb-<name>."
  }

  validation {
    condition     = length(var.relays) <= 7
    error_message = "Peers race at most 7 relays at once; keep the list at 7 or fewer."
  }
}

variable "relay_le_email" {
  description = "Optional contact address for Let's Encrypt on relays."
  type        = string
  default     = ""
}

variable "deletion_protection" {
  description = "Protect Cloud SQL from terraform destroy."
  type        = bool
  default     = true
}

variable "manage_firewall" {
  description = "Create the firewall rules here. Set false when a central firewall repository owns them."
  type        = bool
  default     = true
}

variable "ssh_via_iap" {
  description = "Allow Google's IAP proxy (35.235.240.0/20) to port 22 on all VMs. The only way to reach the core VM."
  type        = bool
  default     = true
}

variable "ssh_allowed_ranges" {
  description = "Public ranges allowed straight to the relays' port 22, e.g. office or VPN egress IPs."
  type        = list(string)
  default     = []

  validation {
    condition     = alltrue([for r in var.ssh_allowed_ranges : !endswith(r, "/0")])
    error_message = "List specific ranges; SSH must not be open to the internet."
  }
}

variable "ssh_admins" {
  description = "IAM members allowed to SSH, e.g. group:netbird-admins@example.com."
  type        = list(string)
  default     = []
}
