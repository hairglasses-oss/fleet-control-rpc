## Summary

<!-- Describe what changed and why. -->

## Verification

- [ ] `go vet ./... < /dev/null`
- [ ] `go test -race -count=1 ./... < /dev/null`
- [ ] `go build ./cmd/fleet-controller ./cmd/fcp < /dev/null`
- [ ] Zero secrets, internal hostnames, CGNAT/private IPs, or personal identifiers added

AI use: <tool and how much it did>
