# Security Policy

## Reporting a Vulnerability

Do **not** open a public GitHub issue for security vulnerabilities.

Report privately via [GitHub Security Advisories](https://github.com/hairglasses-oss/fleet-control-rpc/security/advisories/new) or contact the repository owner, `@hairglasses` on GitHub.

## Security Invariants

- **Fail-closed Access JWT verification**: `Cf-Access-Jwt-Assertion` checks RS256/ES256 JWKS keys, audience allowlists, issuer, and expiry (`internal/controller/api/access.go`).
- **Fail-closed host exclusions**: Compiled-in exclusions in `internal/controller/exclude` cannot be bypassed by registry edits or request parameters.
- **No plaintext secrets**: Never store OAuth tokens, Access service-token secrets, SSH keys, or private host addresses in source or fixtures.
