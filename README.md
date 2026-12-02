# Terraform provider for opsbox

Provision files, environment overrides, and the box's SSH key through the
[opsbox provisioning API](https://github.com/jarrodruggiero/opsbox#provisioning-api).
The provider address is `app.terraform.io/jarrodruggiero/opsbox`.

Enable the provisioning API on the box with `api.token_file` or
`OPSBOX_API_TOKEN_FILE`. The provider uses `OPSBOX_ENDPOINT` and
`OPSBOX_API_TOKEN` when its `endpoint` and `api_token` arguments are empty.
Set `allow_insecure_http` or `OPSBOX_ALLOW_INSECURE_HTTP` to `true` to use a
plain HTTP endpoint on a trusted connection.

## Resources

| Resource | Configuration | Outputs | Import ID |
| --- | --- | --- | --- |
| `opsbox_file` | Home-relative `path`, one of `content_wo` or `content_base64_wo`, and `content_version` | `size`, `revision`, `drifted` | Path, such as `.kube/config` |
| `opsbox_environment` | `name`, `value_wo`, `value_version`, and optional `hidden` | `effective_hidden`, `revision`, `drifted` | Variable name |
| `opsbox_ssh_key` | One resource per opsbox instance | `public_key`, `fingerprint`, `id` | `ssh-key` |

Use `filebase64()` with `content_base64_wo` for binary files. For a planned
upload with known contents, Terraform checks the byte size against the limit
reported by the target opsbox. Opsbox enforces its active limit when the
file is uploaded, including when the contents are first available at apply
or the server predates the limits endpoint. Set the limit on opsbox with
`manager.max_file_size_bytes` or `OPSBOX_MAX_FILE_SIZE_BYTES`.
If an oversized pending upload blocks Terraform's refresh before destroy,
remove the file resource from the configuration and retry the destroy plan.

Environment overrides take effect when a new shell or provider
starts. Opsbox automatically hides credential-like names, and a hidden value
stays hidden until its environment variable is removed.

Terraform 1.11 or later is required for write-only arguments. Use ephemeral,
sensitive inputs for secrets, as shown in the [example](examples/provider/provider.tf).
Increase `content_version` or `value_version` when changing the corresponding
input. After import, set the desired value and its version before applying.

On refresh, the provider compares the API's opaque revision with the last
applied revision. If an external edit changes the revision, the next apply
restores the configured data in place. An unavailable provisioning endpoint
is reported as an error. Opsbox generates the SSH private key on the box, and
the Terraform resource exposes its public key and fingerprint. Applying an
existing SSH key resource preserves that key. Destroying the resource deletes
the key pair.

## Local development

The Go version is pinned in `mise.toml`. With Go and Terraform on PATH, run
`make test` for the Go tests and Terraform lifecycle tests. Set
`TF_ACC_TERRAFORM_PATH` to use a specific local Terraform executable. The tests
run against disposable local HTTP fixtures.

Use `go build -o terraform-provider-opsbox .` to build the provider. To try the
binary with Terraform before publishing, create a temporary Terraform CLI
configuration containing the following, and point `TF_CLI_CONFIG_FILE` at it:

```hcl
provider_installation {
  dev_overrides {
    "app.terraform.io/jarrodruggiero/opsbox" = "/absolute/path/to/terraform-provider-opsbox"
  }
  direct {}
}
```

Run `terraform plan` with that configuration and your local binary. The
override directory is the one containing the executable.
