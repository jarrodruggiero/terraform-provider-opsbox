# Contributing

You need Go (pinned in `mise.toml`) and Terraform 1.11 or later on PATH.

- **`make check`** runs gofmt, `go vet` and `terraform fmt`.
- **`make test`** runs the Go tests and the Terraform lifecycle tests against local
  HTTP fixtures. `TF_ACC_TERRAFORM_PATH` picks a specific Terraform.
- **`make test-manager OPSBOX_SOURCE=/path/to/opsbox`** runs the example and all four
  file paths against that checkout's real API, and checks that the rules and messages
  the provider copies from opsbox still match. It also needs Python with opsbox's
  development requirements, and `ssh-keygen`.

Builds and test files go in `.tmp` in the repository, because some hosts mount `/tmp`
noexec.

CI runs all three, with `make test` on Terraform 1.11 and a recent release, and
`make test-manager` against the opsbox commit pinned in `.github/workflows/test.yml`.
A weekly run uses opsbox's main instead, to catch a rule that opsbox changed.

## Trying a local build

Run `go build -o terraform-provider-opsbox .`, then point `TF_CLI_CONFIG_FILE` at a
file that names the directory holding the binary:

```hcl
provider_installation {
  dev_overrides {
    "registry.terraform.io/jarrodruggiero/opsbox" = "/absolute/path/to/terraform-provider-opsbox"
  }
  direct {}
}
```

Skip `terraform init` and run `terraform plan`.

## Releasing

Record the changes in `CHANGELOG.md`, update the version in the README, then push a
`v*` tag, such as `v0.2.6`, on a commit on main. The workflow refuses a commit that
isn't on main, then builds and signs the zips with GoReleaser and publishes them as a
GitHub release.

It needs the repository secrets `GPG_PRIVATE_KEY` and `PASSPHRASE`, and stops if the
imported key's fingerprint isn't `SIGNING_KEY` in the workflow.

A registry that GitHub's runners can't reach can take releases from there: a sync job
copies each one in, and the registry checks its signature against the release key's
public half.
