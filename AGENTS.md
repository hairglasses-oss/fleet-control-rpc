# AGENTS.md

Repository instructions for automated coding agents working in `fleet-control-rpc`.

## Scope

`fleet-control-rpc` provides the HTTP/2 (`h2c` / TLS) ConnectRPC + gRPC control plane server (`cmd/fleet-controller`), CLI client (`cmd/fcp`), protobuf/Connect service contract (`proto/fleet/v1`), origin-side Cloudflare Access JWT verifier (`internal/controller/api`), host placement exclusion guards (`internal/controller/exclude`), and mesh/probe subsystems (`internal/mesh`, `internal/probe`, `internal/agent`, `internal/accounting`).

## Hard Invariants

1. **Zero secrets or private host literals**: Parameterize endpoints via `FLEET_CONTROLLER_URL` (`https://rpc.example.com` or `http://192.0.2.10:8080`), `FCP_CF_ACCESS_TEAM_DOMAIN` (`example.cloudflareaccess.com`), `FCP_CF_ACCESS_AUD`, and RFC 5737 TEST-NET fixtures. Never hardcode private domains, personal emails, CGNAT/LAN IPs, or real Access credentials.
2. **Fail-closed safety gates**: `fleet-controller` exits `0` immediately unless `FCP_MULTIHOST=1`; `--restore-drill` requires loopback listen and strictly serves `GET`/`HEAD`; `Cf-Access-Jwt-Assertion` verification fails closed without matching JWKS keys and AUD allowlists.
3. **Non-interactive execution**: Always pass `< /dev/null` to commands (`go test -race ./... < /dev/null`). Never use `2>/dev/null`.

## Verification

```sh
gofmt -l .
go vet ./... < /dev/null
go test -race -count=1 ./... < /dev/null
go build ./cmd/fleet-controller ./cmd/fcp < /dev/null
```
