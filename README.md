# Terraform provider for opsbox

Provision credential files, environment overrides, and the box's SSH key through the
[opsbox provisioning API](https://github.com/jarrodruggiero/opsbox#provisioning-api).
The provider address is `app.terraform.io/jarrodruggiero/opsbox`.

Use an Opsbox build with the provisioning API and its `/api/v1/limits` endpoint.
Set `api.token_file` or `OPSBOX_API_TOKEN_FILE` on the box to the absolute
path of a random bearer token, then restart the manager. For example,
`openssl rand -hex 32` generates a suitable token. Opsbox accepts 43 to 256
bearer-token characters with up to two trailing padding characters.

For a remote box, use HTTPS. Set `api.trusted_tls_proxy` or
`OPSBOX_API_TRUSTED_TLS_PROXY` on the box to the proxy IP addresses as seen
by the manager, and configure the proxy to overwrite `X-Forwarded-Proto` with
`https` for TLS requests. For loopback HTTP, such as a local port forward,
set `allow_insecure_http = true` or `OPSBOX_ALLOW_INSECURE_HTTP=true` and use
`localhost` or a loopback IP in the endpoint.

The provider reads `OPSBOX_ENDPOINT` and `OPSBOX_API_TOKEN` when its `endpoint`
and `api_token` arguments are empty.

## Resources

| Resource | Configuration | Outputs | Import ID |
| --- | --- | --- | --- |
| `opsbox_file` | Credential file `path`, one of `content_wo` or `content_base64_wo`, and `content_version` | `size`, `revision`, `drifted` | Path, such as `.kube/config` |
| `opsbox_environment` | `name`, `value_wo`, `value_version`, and optional `hidden` | `effective_hidden`, `revision`, `drifted` | Variable name |
| `opsbox_ssh_key` | One resource per opsbox instance | `public_key`, `fingerprint`, `id` | `ssh-key` |

The API manages four file paths. It checks credential contents on upload.

| Path | Contents |
| --- | --- |
| `.kube/config` | A single kubeconfig YAML mapping with static credentials. Opsbox rejects `exec` and `auth-provider` keys. |
| `.terraform.d/credentials.tfrc.json` | A JSON object with a `credentials` map and one string `token` per host. |
| `.talos/config` | Talos configuration bytes. |
| `.config/local-llm/key` | Local LLM key bytes. |

Use the signed-in Opsbox manager for other file paths.
Use `filebase64()` with `content_base64_wo` for binary files. For a planned
upload with known contents, Terraform checks the byte size against the limit
reported by the target opsbox. Opsbox enforces its active limit on upload, including for
contents first available during apply. Set the limit on opsbox with
`manager.max_file_size_bytes` or `OPSBOX_MAX_FILE_SIZE_BYTES`. The default is
1 MiB and the maximum is 64 MiB. The manager accepts two uploads at once.
The provider retries a busy upload up to four times with exponential backoff.
If an oversized pending upload blocks Terraform's refresh before destroy,
remove the file resource from the configuration and retry the destroy plan.

Environment override names are checked during planning. Configure settings
such as `EDITOR`, `PATH`, and proxy variables in the container environment or
`config.yaml`. Git author and committer names and emails are supported.
Saved overrides take effect when a new shell or provider starts. Opsbox automatically hides
credential-like names, and a hidden value stays hidden until its environment
variable is removed.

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

Run `make test-manager OPSBOX_SOURCE=/path/to/opsbox` to exercise the example
and all four file paths against that checkout's real provisioning API. The test
requires Python with the Opsbox development requirements and `ssh-keygen`. It
starts a loopback manager with a temporary home and Terraform state.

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
