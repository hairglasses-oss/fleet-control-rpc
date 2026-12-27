# Threat model: the control plane

Scope: `fleet-controller` (the HTTP/2 server for Connect, gRPC and `/v1` JSON), the `fcp` client, and the host agent's launch path. Every statement names the file that backs it. Statements marked "read from code" have no test of their own.

## Actors

| Actor | How it reaches the controller | What it may do |
| --- | --- | --- |
| Fleet host agent | Tailnet, node tagged `agent-host` | Post its own heartbeat, probe report and sessions. Read routes. Place work if allowed. |
| Service or mobile node | Tailnet, node tagged `svc` or `mobile` | Read routes and the routes its tag allows. |
| Operator CLI | Tailnet node with a fleet tag, or a Cloudflare Access caller | Place, stop, drain, halt, reserve, schedule maintenance. |
| Teammate node | Tailnet, listed in the registry as a teammate | Observe and peer-mail read routes only (`internal/controller/api/api.go:313-318`). |
| Cloudflare Access caller | Internet, through a tunnel connector | Whatever a `svc`-tagged caller may do, as principal `cf-access:<identity>`. Cannot write host routes (`access_test.go`, `TestAccessVerifiesTunnelJWTAndPreservesDirectTailnet`, step 5). |
| Anyone else on the network | Direct connection | Nothing except routes that answer without identity (see below). |
| A compromised fleet host | Valid agent identity for its own host | Everything its own host identity may do. See Limits. |

## Trust boundaries

1. Network edge to controller. Identity comes from the tailnet: the controller asks the local tailnet daemon who owns the remote address (`internal/controller/api`, `ExecWhois`). A caller with no identity gets 403 `unknown node` (`api.go:298-307`).
2. Cloudflare edge to controller. Optional. When enabled, a JWT in `Cf-Access-Jwt-Assertion` is verified at the origin (`access.go`).
3. Controller to host. Placed work is launched by running the agent over ssh with the launch spec on standard input (`internal/controller/launch`).
4. Host agent to child process. Secret references are resolved on the host, into the child environment only.
5. Controller to disk. One SQLite file and receipt files; the controller trusts them as local state.

## Authentication and authorisation as implemented

Read from `internal/controller/api/api.go:243-327` and `access.go`.

1. If `FCP_MULTIHOST` is not `1`, the process exits 0 and serves nothing (`cmd/fleet-controller/main.go:90-93`, test `TestRunExitsZeroWithoutFlag`). Inside a running server, a request while the flag is off gets 503.
2. `GET` or `HEAD /metrics` from an address in `--metrics-allow-cidrs` skips identity (`metricsAdmitted`). The default is empty, which means every route needs identity.
3. A caller whose node has no fleet tag (`agent-host`, `svc` or `mobile`) is refused on every route except `/v1/healthz` (`api.go:309-324`, test `TestUntaggedCallerRefusedEverywhere`). Network reach is not treated as authority.
4. Host write routes need the `agent-host` tag and a node name equal to the host id, its registry name, or one of its registry aliases; the refusal is logged and counted by reason (`authHost`, `api.go:391-429`).
5. A teammate node is limited to a fixed list of read routes (`teammateRouteAllowed`, test `internal/controller/api/teammate_test.go`).
6. `--dev-whois NAME` treats every caller as one node. The controller prints a warning, and the README says loopback only. Nothing in the code stops it from being used on another address (read from code).

### Cloudflare Access: what "fail closed" covers

The verifier is fail-closed when it is on, and it is off by default. The two statements are consistent once stated exactly.

- Off: `ParseAccessConfig` returns no configuration when the audience, team domain and JWKS URL are all empty, and `main.go` then builds no verifier (`access.go:123-129`, `main.go:172-185`; test `TestParseAccessConfig`, first assertion). The `--cf-access-aud` help text says "empty = disabled". With no verifier, the handler does not look at `Cf-Access-Jwt-Assertion`; the caller keeps its tailnet node identity (test `TestAccessOffDoesNotReadJWT`, added with this document).
- Half set: if any of the three is set, the audience and one of team domain or JWKS URL must both be set, or the controller exits with status 64 and does not start (`access.go:130-136`, `main_test.go` `TestRunBadCFAccessConfig`; `TestParseAccessConfig` rows 2 and 3).
- On: a request that carries a JWT, a tunnel header (Cloudflare headers) or a tunnel host name goes down the Access path (`api.go:261-296`). It must verify or it is refused. A missing token is 401. Signature algorithms are RS256 and ES256 only; the key id must be known; a JWKS fetch failure or an unknown key id refuses; `exp` is required; the audience must match one configured value (constant-time compare); the issuer must match when set, and it is set when a team domain is given; a token with no identity claim is refused (`access.go`, `VerifyToken`). Red controls for forged, expired and wrong-audience tokens: `TestAccessRedControlsRejectForgedExpiredWrongAUD`.
- On, with tunnel nodes configured: a request carrying Access signals from a node that is not a listed tunnel node is refused 403 (`api.go:271-274`, read from code). `--cf-access-strict-tunnel-nodes` also sends every request from a listed tunnel node down the Access path, so a request without a token from that node is refused (`api.go:265`; test `TestAccessJWKSKeyRotationAndStrictTunnelNode`).
- On, but a request carries no JWT, no Cloudflare header and no tunnel host name, and does not come from a strict tunnel node: it takes the ordinary tailnet path. That keeps direct tailnet callers working (test step 1 and 2 in `TestAccessVerifiesTunnelJWTAndPreservesDirectTailnet`).

Consequence, read from code and not tested: with Access off, a request that arrives through a tunnel connector running on a tagged tailnet node is seen as coming from that node. The deployment must not run a tunnel connector against this controller without turning Access on and listing the connector as a tunnel node.

## Secrets handling

- The controller, the ledger and the launch spec hold references and identities only. The ledger row never holds a command line, environment value or path (`internal/controller/ledger/ledger.go`, package comment).
- A request whose environment holds `op://` references is placed only on a host whose tool facts are fresh and report the secret route ready; absent, stale or unknown facts reject (`internal/controller/place/secrets.go`, tests in `secrets_test.go`).
- On the host, the agent refuses to launch such a request unless the secret resolver reports ready, and then puts the resolver in front of the command (`internal/agent/launch.go:434-444`). The resolver is a separate program on the host. It is not in this repository, and this repository cannot show how it stores or protects values. The README's table of outside tools lists it.
- The Access client secret for `fcp --cf-access-from-env` comes from the caller's environment (`CF_ACCESS_CLIENT_ID`, `CF_ACCESS_CLIENT_SECRET`, see the README).
- The secret scan in `.github/workflows/security.yml` runs on every push and weekly. It is a detector, not proof that no secret was ever committed.

## Not covered

- A compromised host. A host agent that lies about its own probe report, units or exit codes is believed for its own host. There is no attestation of the agent.
- The tailnet itself, its access rules, and the tailnet daemon that answers the identity lookup.
- Denial of service. There are body size limits (`decodeBody`) and a JWKS body cap, but no rate limit on callers.
- Transport encryption on the direct path. The README and tests use `h2c` on loopback; encryption on a real deployment comes from the tailnet or TLS, which this repository does not configure.
- Anything the resolver or the host's secret store does with values.
- Supply chain beyond the workflows listed in `.github/workflows` (secret scan, OSV scan, `go vet`, race tests, and `govulncheck` after PB-13).
- Two controllers on one store, and the epoch as a token checked by other services (see [DESIGN.md](DESIGN.md)).

## Next

[failure-modes.md](failure-modes.md) and [RUNBOOK.md](RUNBOOK.md).
