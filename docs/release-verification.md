# Verifying a release

Releases from `v0.1.1` on are built by `.github/workflows/release.yml` on a tag push. Each release carries:

- `fleet-controller` and `fcp` binaries for linux/amd64, linux/arm64 and darwin/arm64, built with `CGO_ENABLED=0`, `-trimpath` and an empty build id.
- `SHA256SUMS` over those binaries.
- An SPDX JSON software bill of materials (`fleet-control-rpc_<tag>.spdx.json`).
- Two signed attestations per binary, stored by GitHub and logged in the public Sigstore transparency log: SLSA build provenance, and the SBOM.

`v0.1.0` is a source-only tag made before this workflow existed. It has no binaries and no attestations.

## Check a download

```console
$ sha256sum --check --ignore-missing SHA256SUMS
$ gh attestation verify fcp_v0.1.1_linux_amd64 --repo hairglasses-oss/fleet-control-rpc
$ gh attestation verify fcp_v0.1.1_linux_amd64 --repo hairglasses-oss/fleet-control-rpc \
    --predicate-type https://spdx.dev/Document/v2.3
```

The first `gh attestation verify` checks the build provenance: that the file was built by this repository's release workflow from the tagged commit. The second checks the SBOM attestation for the same file.

## What this does and does not show

- It shows which workflow, repository and commit produced a binary, and that the binary was not changed after the build.
- It does not show that the source is free of defects, and it does not cover a binary you build yourself.
- The signing identity is the workflow run's short-lived certificate. No long-lived signing key exists for this project.
