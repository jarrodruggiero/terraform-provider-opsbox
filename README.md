# Terraform provider for opsbox

Set up an [opsbox](https://github.com/jarrodruggiero/opsbox) from code: its
credential files, environment variables and SSH key. Secrets are write-only, so
they never enter Terraform's plan or state, and changes made outside Terraform show
up as drift.

Needs Terraform 1.11 or later, and an opsbox with its
[provisioning API](https://github.com/jarrodruggiero/opsbox/blob/main/docs/provisioning-api.md)
turned on.

## Install

The provider isn't in the public Terraform Registry yet. Download the zip for your
platform from the [latest release](https://github.com/jarrodruggiero/terraform-provider-opsbox/releases/latest)
into Terraform's local plugin directory, without unzipping it:

```sh
dir=~/.terraform.d/plugins/registry.terraform.io/jarrodruggiero/opsbox
mkdir -p "$dir"
curl -fsSL --output-dir "$dir" -O \
  https://github.com/jarrodruggiero/terraform-provider-opsbox/releases/download/v0.2.5/terraform-provider-opsbox_0.2.5_linux_amd64.zip
```

`terraform init` then finds it there.

## Use

```hcl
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

# The bearer token comes from OPSBOX_API_TOKEN.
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
```

The same configuration is in [`examples/provider`](examples/provider/provider.tf).

## Provider settings

| Argument | Variable | Notes |
| --- | --- | --- |
| `endpoint` | `OPSBOX_ENDPOINT` | HTTPS, except on loopback |
| `api_token` | `OPSBOX_API_TOKEN` | The token in the box's `api.token_file` |
| `allow_insecure_http` | `OPSBOX_ALLOW_INSECURE_HTTP` | Allows HTTP to `localhost` or a loopback IP |

- **Over HTTPS,** opsbox must trust the proxy (`api.trusted_tls_proxy`) and know the
  endpoint's name (`manager.hosts`), or it answers HTTP 421. For a private CA, add it
  to the system's trust store, or set `SSL_CERT_FILE` on Linux.
- **Over loopback HTTP,** the connection must reach opsbox on its own loopback, as
  `kubectl port-forward` does. A port published by Docker doesn't, and gets HTTP 404.

## Resources

| Resource | Arguments | Outputs | Import ID |
| --- | --- | --- | --- |
| `opsbox_file` | `path`, `content_version`, and `content_wo` or `content_base64_wo` | `size`, `revision`, `drifted` | The path |
| `opsbox_environment` | `name`, `value_wo`, `value_version`, and optional `hidden` | `effective_hidden`, `revision`, `drifted` | The name |
| `opsbox_ssh_key` | None | `public_key`, `fingerprint`, `id` | `ssh-key` |

Raise `content_version` or `value_version` to send a new value: Terraform can't see
that a write-only one changed. If something else changes it on the box, the next
apply puts yours back. After an import, set the value and its version before you
apply. Use one resource for each path or name, because two overwrite each other.

**`opsbox_file`** manages four paths:

| Path | Contents |
| --- | --- |
| `.kube/config` | A kubeconfig with static credentials: no `exec` or `auth-provider` |
| `.talos/config` | A talosconfig |
| `.terraform.d/credentials.tfrc.json` | JSON with a `credentials` map and a `token` for each host |
| `.config/local-llm/key` | A local LLM's API key |

- For binary contents, use `content_base64_wo = filebase64("…")`.
- Empty contents are refused. To remove a file from the box, remove its resource.
- The size limit is the box's `manager.max_file_size_bytes`, 1 MiB by default. If
  its check stops a destroy, run `terraform destroy -refresh=false`.

**`opsbox_environment`** applies when a shell or provider next starts. Opsbox refuses
names such as `PATH`, `EDITOR` and the proxy variables, which belong in the
container's environment or `config.yaml`. It hides names that look like credentials,
and a hidden value stays hidden until it's deleted.

**`opsbox_ssh_key`** generates a key only when the box has none, and deletes it on
destroy. The private half never leaves the box. If the box already has a key, applies
fail until you import it:

```hcl
import {
  to = opsbox_ssh_key.box
  id = "ssh-key"
}
```

## More

- [Changelog](CHANGELOG.md), including what broke between 0.1.0 and 0.2
- [Contributing](CONTRIBUTING.md): building, testing and releasing
