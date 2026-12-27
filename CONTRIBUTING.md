# Contributing to fleet-control-rpc

Thank you for contributing!

## Development Setup

Requirements:
- Go `1.26` or newer

Run checks before opening a PR:

```sh
gofmt -l .
go vet ./... < /dev/null
go test -race -count=1 ./... < /dev/null
go build ./cmd/fleet-controller ./cmd/fcp < /dev/null
```

## Guidelines

1. Parameterize controller URLs, tunnel hostnames, and team domains (`rpc.example.com`, `example.cloudflareaccess.com`, RFC 5737 / `example.com` fixtures).
2. Keep `internal/controller/exclude` host placement guards and `internal/controller/api` Cloudflare Access JWT verification strictly fail-closed.
3. Preserve race-clean concurrency (`go test -race -count=1 ./...`).
4. Ensure all files remain `MIT`-compatible under `REUSE.toml`.
