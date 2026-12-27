# Roadmap

## Current (pre-release)

- [x] `proto/fleet/v1` ConnectRPC + gRPC `h2c` server (`cmd/fleet-controller`) & CLI (`cmd/fcp`)
- [x] Fail-closed origin `Cf-Access-Jwt-Assertion` JWKS verifier (`internal/controller/api`)
- [x] Static + registry host exclusion policy (`internal/controller/exclude`)
- [x] Read-only loopback `--restore-drill` mode and backup-receipt reporting (`internal/controller/api/storebackup.go`); the backup job itself is external (see `docs/RUNBOOK.md`)

## Planned

- [ ] `buf.yaml` lint/breaking checks for `proto/fleet/v1`
- [ ] Optional mTLS client-certificate subject verification alongside Access JWTs
- [ ] Pre-built release container images via GoReleaser
