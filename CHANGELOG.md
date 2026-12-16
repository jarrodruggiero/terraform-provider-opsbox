# Changelog

## 0.2.3 (2026-12-16)

The first 0.2 release with files. 0.2.2 failed to sign: the old release key's
stored passphrase didn't unlock it, so releases are now signed with a
new key, BDBC69324C81DC253617EBF5FC10B49FB2D08EFE (key ID FC10B49FB2D08EFE).

## 0.2.2 (never published)

0.2.1's release failed to sign its checksums, and published nothing. Signing
now gives gpg the passphrase directly (loopback) instead of through gpg-agent.

## 0.2.1 (never published)

The first 0.2 release: the v0.2.0 tag was pushed, but its release workflow
published nothing. 0.2.1 has everything listed under 0.2.0, plus:

- Releases are signed zips on the GitHub release, and a private registry
  takes them from there. HCP Terraform's registry is no longer used.

## 0.2.0 (never published)

Breaking changes, to match the opsbox provisioning API:

- A remote endpoint needs HTTPS through a proxy that opsbox trusts. Plain HTTP
  works only on loopback, with `allow_insecure_http`.
- The API token must be 43 to 256 characters before optional padding, not all
  the same character.
- `opsbox_file` manages only `.kube/config`, `.talos/config`,
  `.terraform.d/credentials.tfrc.json` and `.config/local-llm/key`, and refuses
  empty contents. Remove a resource for any other path from the configuration:
  the next plan drops it from state with a warning, and the file stays on the
  box.
- `opsbox_environment` refuses the names opsbox restricts, and checks values
  during planning.
- The provider reads the upload limit from `/api/v1/limits`, which older opsbox
  builds lack.
- `opsbox_ssh_key` no longer adopts a key the box already has. Import it with
  the ID `ssh-key`.

Other changes:

- Errors say what failed: opsbox's own refusals, TLS and DNS errors, the Host
  allowlist (HTTP 421), and a missing endpoint or token. Other response bodies
  stay out of errors.
- At most two uploads run at once, and a busy box is retried for up to 30
  seconds. Large uploads get time to finish.
- A key replaced outside Terraform is never deleted.
- CI, Dependabot, and a release workflow.

## 0.1.0 (2026-12-02)

First release, with `opsbox_file`, `opsbox_environment` and `opsbox_ssh_key`.
