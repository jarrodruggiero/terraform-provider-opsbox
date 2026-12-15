# Terraform provider for opsbox

Provision credential files, environment overrides, and the box's SSH key through the
[opsbox provisioning API](https://github.com/jarrodruggiero/opsbox#provisioning-api).
The provider address is `registry.terraform.io/jarrodruggiero/opsbox`
(`source = "jarrodruggiero/opsbox"`). It isn't in the public Terraform Registry yet:
releases are signed zips on this repository's GitHub releases.

Use an opsbox build with the provisioning API and its `/api/v1/limits` endpoint.
Set `api.token_file` or `OPSBOX_API_TOKEN_FILE` on the box to the absolute
path of a random bearer token, then restart the manager. For example,
`openssl rand -hex 32` generates a suitable token. Opsbox accepts 43 to 256
bearer-token characters with up to two trailing padding characters, as long as
they are not all the same character.

For a remote box, use HTTPS. Set `api.trusted_tls_proxy` or
`OPSBOX_API_TRUSTED_TLS_PROXY` on the box to the proxy IP addresses as seen
by the manager, and configure the proxy to overwrite `X-Forwarded-Proto` with
`https` for TLS requests. Unless the endpoint is an IP address, add its host
name to `manager.hosts` or `OPSBOX_MANAGER_HOSTS`, or the manager answers
HTTP 421. Terraform must trust the proxy's certificate: add a private CA to the
system's trust store, or on Linux set `SSL_CERT_FILE`.

For loopback HTTP, set `allow_insecure_http = true` or
`OPSBOX_ALLOW_INSECURE_HTTP=true` and use `localhost` or a loopback IP in the
endpoint. The manager must see the connection arrive on its own loopback, as it
does through `kubectl port-forward` to its pod. A port that Docker publishes on
the host arrives from the Docker bridge instead, and the manager answers HTTP 404.

The provider reads `OPSBOX_ENDPOINT` and `OPSBOX_API_TOKEN` when its `endpoint`
and `api_token` arguments are empty.

## Resources

| Resource | Configuration | Outputs | Import ID |
| --- | --- | --- | --- |
| `opsbox_file` | Credential file `path`, one of `content_wo` or `content_base64_wo`, and `content_version` | `size`, `revision`, `drifted` | Path, such as `.kube/config` |
| `opsbox_environment` | `name`, `value_wo`, `value_version`, and optional `hidden` | `effective_hidden`, `revision`, `drifted` | Variable name |
| `opsbox_ssh_key` | One resource per opsbox instance | `public_key`, `fingerprint`, `id` | `ssh-key` |

The API manages four file paths, and the signed-in manager handles any others.
The API checks credential contents on upload.

| Path | Contents |
| --- | --- |
| `.kube/config` | A single kubeconfig YAML mapping with static credentials. Opsbox rejects `exec` and `auth-provider` keys. |
| `.terraform.d/credentials.tfrc.json` | A JSON object with a `credentials` map and one string `token` per host. |
| `.talos/config` | Talos configuration bytes. |
| `.config/local-llm/key` | Local LLM key bytes. |

Use `filebase64()` with `content_base64_wo` for binary files. Empty contents
are refused, because an unset variable is likelier than an intent to empty a
credential file: to remove a file from the box, remove its resource. For a planned
upload with known contents, Terraform checks the byte size against the limit
reported by the target opsbox. Opsbox enforces its active limit on upload,
including for contents first available during apply. Set the limit on opsbox
with `manager.max_file_size_bytes` or `OPSBOX_MAX_FILE_SIZE_BYTES`. The default
is 1 MiB and the maximum is 64 MiB. The manager accepts two uploads at once,
from its page and the API together, so the provider uploads at most two files
at a time and retries a busy upload for up to 30 seconds. If the size check of
a pending upload stops `terraform destroy`, run `terraform destroy -refresh=false`.

Environment override names and values are checked during planning. Configure
settings such as `EDITOR`, `PATH`, and proxy variables in the container
environment or `config.yaml`. Git author and committer names and emails are
supported. Saved overrides take effect when a new shell or provider starts.
Opsbox automatically hides credential-like names, and a hidden value stays
hidden until the saved override is deleted.

Manage each file path, environment variable, and box with a single resource.
Two resources for the same path or variable overwrite each other on every apply.

Terraform 1.11 or later is required for write-only arguments. Use ephemeral,
sensitive inputs for secrets, as shown in the [example](examples/provider/provider.tf).
Increase `content_version` or `value_version` when changing the corresponding
input. After import, set the desired value and its version before applying.

On refresh, the provider compares the API's opaque revision with the last
applied revision. If an external edit changes the revision, the next apply
restores the configured data in place. An unavailable provisioning endpoint
is reported as an error.

Opsbox generates the SSH private key on the box, and `opsbox_ssh_key` exposes
its public key and fingerprint. The resource creates a key only when the box
has none, and destroying the resource deletes the key pair. If the box already
has a key, because it was made or replaced outside Terraform or because an
interrupted apply generated it, the plan warns and applies fail until you
import the key with the ID `ssh-key`, for example with an `import` block, or
remove the resource. The provider never deletes a key it does not manage.

## Upgrading from v0.1.0

- Remote endpoints need HTTPS through a trusted proxy, and plain HTTP works only
  on loopback. The API token must be at least 43 characters.
- `opsbox_file` manages only the four paths above, so a configuration with any
  other path fails validation. Remove those resources from the configuration.
  The next plan drops them from state with a warning and leaves the files on
  the box. Empty contents are refused too.
- `opsbox_environment` refuses names that opsbox restricts. Remove those
  resources from the configuration, and Terraform deletes the saved overrides.
- The provider reads the upload limit from `/api/v1/limits`, so update opsbox
  to a build that has it.
- `opsbox_ssh_key` no longer adopts a key the box already has when it is
  created. Import that key instead.

## Local development

The Go version is pinned in `mise.toml`. With Go and Terraform 1.11 or later on
PATH, run `make check` for gofmt, `go vet` and `terraform fmt`, and `make test`
for the Go tests and Terraform lifecycle tests. Set `TF_ACC_TERRAFORM_PATH` to
use a specific local Terraform executable. The tests run against disposable
local HTTP fixtures. Builds and test files go in `.tmp` in the repository
rather than `/tmp`, which some hosts mount noexec.

Run `make test-manager OPSBOX_SOURCE=/path/to/opsbox` to exercise the example
and all four file paths against that checkout's real provisioning API. The test
requires Python with the opsbox development requirements, Go and Terraform on
PATH, and `ssh-keygen`. It starts a loopback manager with a temporary home and
Terraform state. It also checks that the rules and messages the provider copies
from opsbox still match it.

CI runs `make check`, `make test` on Terraform 1.11 and the newest release, and
`make test-manager` against the opsbox commit pinned in
`.github/workflows/test.yml`. A weekly run tests against opsbox's main instead,
to catch a rule that opsbox changed.

Use `go build -o terraform-provider-opsbox .` to build the provider. To try the
binary with Terraform before publishing, create a temporary Terraform CLI
configuration containing the following, and point `TF_CLI_CONFIG_FILE` at it:

```hcl
provider_installation {
  dev_overrides {
    "registry.terraform.io/jarrodruggiero/opsbox" = "/absolute/path/to/terraform-provider-opsbox"
  }
  direct {}
}
```

Run `terraform plan` with that configuration and your local binary. The
override directory is the one containing the executable.

## Releasing

Record the changes in `CHANGELOG.md`, then push a `v*` tag, such as `v0.2.1`,
on a commit on main. The release workflow stops if the tagged commit is not on
main, then builds and signs the zips with GoReleaser and publishes them as a
GitHub release. It needs the repository secrets `GPG_PRIVATE_KEY` and
`PASSPHRASE`: the release key's private half, and its passphrase. The release
key's fingerprint is `SIGNING_KEY` in the workflow, and the release stops if the
imported key isn't that one.

A registry that GitHub's runners can't reach can take a release from there: a
sync job copies each new GitHub release into it, and the registry checks the
signature against the release key's public half.
