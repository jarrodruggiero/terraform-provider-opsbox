terraform {
  required_version = ">= 1.11.0"
  required_providers {
    opsbox = {
      source  = "jarrodruggiero/opsbox"
      version = "~> 0.2.5"
    }
  }
}

variable "kubeconfig" {
  type      = string
  sensitive = true
  ephemeral = true
}

# Supply the bearer token through OPSBOX_API_TOKEN.
provider "opsbox" {
  endpoint = "https://opsbox.example.com"
}

resource "opsbox_file" "kubeconfig" {
  path            = ".kube/config"
  content_wo      = var.kubeconfig
  content_version = 1 # raise it to upload new contents
}

resource "opsbox_environment" "timezone" {
  name          = "TZ"
  value_wo      = "Australia/Melbourne"
  value_version = 1
}

resource "opsbox_ssh_key" "box" {}

output "opsbox_ssh_public_key" {
  value = opsbox_ssh_key.box.public_key
}

output "opsbox_ssh_fingerprint" {
  value = opsbox_ssh_key.box.fingerprint
}
