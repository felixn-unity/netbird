terraform {
  required_version = ">= 1.5"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }

  # Keep state in a GCS bucket only the deployers can read: it holds the
  # generated secrets. See backend.tf.example.
}

provider "google" {
  project = var.project
  region  = var.region
}
