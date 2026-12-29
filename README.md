# fleet-control-rpc

![Category: Control Plane RPC](https://img.shields.io/badge/Category-Control_Plane_RPC-0f766e)
![Stability: Preview](https://img.shields.io/badge/Stability-Preview-d97706)
![License: MIT](https://img.shields.io/badge/License-MIT-2563eb)

A machine gets work only if it can prove it is fit: a check that cannot run counts as a no, with [a few listed exceptions](#what-i-built). This control plane decides which machine in a small fleet may run the next long-running AI coding agent session, launches it there, and keeps a ledger of what ran.

On the first public commit the race-enabled test suite passed on a second host, 30 packages ok and 0 failed; release v0.1.1 was downloaded and its checksum and [build provenance](docs/release-verification.md) verified. No recorded result yet shows placement quality or time saved.

The public history is short because this repository is a cleaned copy of a longer private history; see [PROVENANCE.md](PROVENANCE.md).

## The problem

I run Claude Code, Codex and Gemini CLI sessions unattended across several Linux and macOS workstations. Each session can run for hours, holds provider quota, and competes for CPU and memory with every other session on that host. Picking a host by hand does not scale, and picking one on stale or missing data is worse: a session lands on a host that is draining, out of memory, or has not proven it is healthy, and hours of work are lost.

`fleet-control-rpc` makes placement a decision the system can defend. A host is eligible only on positive, fresh evidence. Anything the controller cannot measure counts as a rejection, never a guess, with a few exceptions listed under "What I built".

## Demo

Checked on December 28, 2026 from a fresh checkout with Go 1.27, using the commands in [Run it locally](#run-it-locally): `healthz` returns `ok=true` and `hosts` prints exactly this table.

```console
$ fcp --url http://127.0.0.1:8080 --grpc hosts
HOST      STATE                  LIVENESS  HEARTBEAT
laptop-1  unverified (excluded)  NEVER     never
node-1    unverified (excluded)  NEVER     never
node-2    unverified (excluded)  NEVER     never
```

No host has sent a heartbeat or a verification receipt yet, so none is placeable. That is the intended default.

Built with Go, ConnectRPC and gRPC, and SQLite: about 49,000 lines of code (not counting generated protobuf files) and 53,000 lines of tests.

## How it works

```mermaid
flowchart LR
  CLI["fcp CLI"] -->|Connect / gRPC / REST over h2c or TLS| API
  subgraph Controller["fleet-controller"]
    API["API + Cloudflare Access JWT check"] --> PLACE["place: pure eligibility and scoring"]
    API --> STORE[("SQLite store: single writer, leases, epochs")]
    TICK["tick: queue, deadlines, drain"] --> STORE
    PLACE --> STORE
    LEDGER["ledger: one row per finished placement"] --> STORE
    LAUNCH["launch: runs the agent over ssh, spec on stdin"]
  end
  PLACE --> LAUNCH
  LAUNCH --> AGENT
  subgraph Host["each fleet host"]
    AGENT["fleet-host-agent: probe, heartbeat, launch in systemd user scope"]
    RELAY["fleet-mesh relay + stdio MCP tools"]
  end
  AGENT -->|heartbeat + probe report| API
```

| Piece | What it decides |
| --- | --- |
| `internal/controller/place` | Which host may run a request. Pure functions of a store snapshot, a clock value and a verification receipt. A label that starts with `unknown:` satisfies no class; a missing heartbeat or a receipt that is not a fresh pass makes the host ineligible. |
| `internal/controller/store` | Single-writer SQLite with explicit `BEGIN IMMEDIATE` transactions. Seats are leases with a per-seat epoch counter. A launch needs a current, unexpired lease for its own placement, and an expired lease keeps its seat fenced until the host reports the unit absent (see [docs/DESIGN.md](docs/DESIGN.md)). |
| `internal/agent` | Per-host daemon: publishes the probe report, heartbeats live units, launches placed work in systemd user scopes. It never reads a secret value; credentials arrive as references resolved only into the child environment. |
| `internal/probe` | Read-only resource classification (CPU, memory, Linux PSI pressure, seats). Every collector reads through one interface, so the same code runs on a live host and on fixture trees in tests. |
| `internal/controller/drain` | Tells sessions on a draining host that it stopped taking work. It only sends messages; nothing is killed or migrated. |
| `internal/controller/ledger` | Builds the record of a finished placement. It never stores a command line, environment value or path, only identities, labels, times and numbers. |
| `internal/mesh` | Cross-host messaging between agent sessions, plus a standard-library stdio MCP server that exposes the mesh to Claude Code and Codex. |
| `internal/controller/api` | ConnectRPC, gRPC and JSON on one HTTP/2 listener, with optional origin-side Cloudflare Access JWT verification. It is off when the audience, team-domain and JWKS settings are all empty; once any is set, the settings must be complete or the controller will not start, and a request that carries a JWT or tunnel signal is refused unless the signature, audience, issuer and times check out (see [docs/threat-model.md](docs/threat-model.md)). |

Safety defaults: the server exits `0` unless `FCP_MULTIHOST=1` is set, a `HALT` file refuses new placements (and an unreadable one also refuses), and `--restore-drill` boots a restored store read-only on loopback, serving only `GET` and `HEAD`.

## Run it locally

Needs Go 1.26 or later. No credentials, no network access to providers.

```sh
go test -race -count=1 ./... < /dev/null
go build -o bin/fleet-controller ./cmd/fleet-controller < /dev/null
go build -o bin/fcp ./cmd/fcp < /dev/null

# Start a loopback controller against the three-host test registry
FCP_MULTIHOST=1 ./bin/fleet-controller --listen 127.0.0.1:8080 --dev-whois node-1 \
  --db ./local.sqlite --registry internal/controller/registry/testdata/hosts3.yaml < /dev/null &

./bin/fcp --url http://127.0.0.1:8080 --grpc healthz < /dev/null
./bin/fcp --url http://127.0.0.1:8080 --grpc hosts < /dev/null
```

`--dev-whois` treats every caller as one node and is for loopback tests only. With `FLEET_EXCLUDED_HOST_PREFIXES` and `FLEET_EXCLUDED_HOST_PREFIXES_FILE` both unset, the controller prints a warning on stderr and applies only the built-in generic exclusions (see Controller settings).

## What I built

I designed and maintain this controller as the scheduling layer under my own multi-host agent fleet. The parts I would point a reviewer to:

- **Three-outcome checks.** Every eligibility check can pass, fail, or be unable to run, and "unable to run" denies. A probe that cannot read a value reports `unknown:` rather than a default, and placement treats that as a rejection. There are deliberate exceptions where a missing reading does not deny: the optional per-tool canary (a host that reports a failed canary for the requested tool is refused, one that reports no canary is not; `internal/controller/place/tools.go:128-132`), the host-pressure check (a load or PSI value the agent did not report is not a rejection; `internal/controller/place/place.go:394-403`) and the optional per-host session cap (a stale session list or unknown CPU count is recorded as `sessions_unknown`, not rejected; `place.go:404-416`).
- **Leases with fencing.** Placement seats are leases with epochs in SQLite. A placement cannot move from reserved to launching without a current lease, and an expired lease still fences its seat until the host confirms the unit is gone, so a restart or network split does not free a seat that may still be running work. The epoch is a counter recorded on each lease; no code path compares an epoch sent by a caller (`ErrEpochFenced` is returned from `internal/controller/store/placements.go:295`).
- **No secrets in the control plane.** The controller, ledger and launch spec carry references and identities only; secret values are resolved on the target host into the child process.
- **Tests as the spec.** The test suite is larger than the code. Probes and placement run against fixture trees and an injected clock, so the race-enabled suite runs offline with no credentials.

## Reading order

1. `README.md` (this file): what it is and how to run it.
2. `docs/DESIGN.md`: problem, design, alternatives, limits.
3. `internal/controller/model/model.go`: the types and constants (lease TTL, freshness limits, errors).
4. `internal/controller/place/place.go`: the eligibility checks and ranking, as pure functions.
5. `internal/controller/store/leases.go`: seats, leases, epochs, renewal and expiry.
6. `internal/controller/store/placements.go`: placement states and the launch lease check.
7. `internal/controller/exclude/exclude.go`: the compiled-in placement exclusion.
8. `internal/controller/api/api.go`: the request handler, identity and authorisation.
9. `internal/controller/api/outage_replay_test.go`: a controller outage and restart, end to end.
10. `docs/failure-modes.md`: each fault, what happens, which test shows it.
11. `docs/threat-model.md`: actors, trust boundaries, what is not covered.
12. `docs/RUNBOOK.md`: start, stop, back up, restore, and what to check when a placement is refused.
13. `docs/release-verification.md`: what a release contains and how to check its build provenance and SBOM.

## How this was built

AI coding agents wrote most of the code, tests and documents in this repository under the owner's direction; their instruction files are [AGENTS.md](AGENTS.md), [CLAUDE.md](CLAUDE.md) and [GEMINI.md](GEMINI.md). On pull requests to `main` and pushes to it, [CI](.github/workflows/ci.yml) runs `go vet`, `govulncheck`, the race-enabled tests and both builds, and a [security scan](.github/workflows/security.yml) looks for secrets and vulnerable dependencies. The [pull request template](.github/PULL_REQUEST_TEMPLATE.md) asks each new pull request to name the AI tool and how much it did; commits carry no AI trailers. You can repeat the tests yourself with [Run it locally](#run-it-locally).

## Related repositories

- [agent-eval-bench](https://github.com/hairglasses-oss/agent-eval-bench): scores a change to an agent harness against a fixed task set, with exact paired statistics and red controls that fail closed.
- [agent-sdk-harness](https://github.com/hairglasses-oss/agent-sdk-harness): a small planner, workers and reviewer harness on the Claude Agent SDK, with a default-deny tool gate and a budget guard.
- [agent-resilience-go](https://github.com/hairglasses-oss/agent-resilience-go): circuit breakers, cancellable retries and coordinated service shutdown in Go.
- [agent-latency-go](https://github.com/hairglasses-oss/agent-latency-go): concurrent bounded latency windows in Go.

## Reference

### Features

- **Dual-protocol ConnectRPC + gRPC + REST (`h2c`)**: Serves protobuf Connect/gRPC calls (`FleetService`) alongside `/v1/*` JSON endpoints and `/metrics` on `:8080`.
- **Origin Cloudflare Access JWT verifier**: Validates `Cf-Access-Jwt-Assertion` (RS256/ES256 JWKS fetch & cache, AUD allowlist, team issuer, strict tunnel node enforcement).
- **Safety-gated runtime**: Exits `0` immediately unless `FCP_MULTIHOST=1`; `--restore-drill` locks to loopback with strict `GET`/`HEAD` filtering.
- **Deterministic host & network probes**: Race-tested host classification, Linux PSI/resource health, placement scoring, and host exclusions (`internal/controller/exclude`).

### More commands

Run `go vet ./... < /dev/null` alongside the race-enabled tests in [Run it locally](#run-it-locally).

### Benchmarks

Benchmarks cover the placement check and ranking (`internal/controller/place/place_bench_test.go`) and the lease paths (`internal/controller/store/leases_bench_test.go`). Run them with:

```sh
go test -run '^$' -bench . -benchtime=1x ./internal/controller/place/ ./internal/controller/store/ < /dev/null
```

`-benchtime=1x` only proves they run. No figures are published here yet: the only longer run so far was on a host under heavy load, and a single noisy run is not a number worth quoting. Use `-benchtime=2s -count=5` on a quiet machine and compare runs with `benchstat`.

Without `FCP_MULTIHOST=1` the controller exits `0` and serves nothing:

```sh
./bin/fleet-controller < /dev/null
```

To reach a controller behind Cloudflare Access (`https://rpc.example.com`):

```sh
FLEET_CONTROLLER_URL=https://rpc.example.com \
  CF_ACCESS_CLIENT_ID=... CF_ACCESS_CLIENT_SECRET=... \
  ./bin/fcp --cf-access-from-env --grpc hosts < /dev/null
```

### Simulate the next candidate review

Use `autonext-plan` to select a local action from an explicit synthetic fixture. Supply the requested action, fixture ID, evaluation time and inline JSON. The checked-in example selects `review-candidate` at the specified time.

```sh
fixture=$(cat cmd/fcp/testdata/candidate-review.json)
go run ./cmd/fcp autonext-plan review-candidate fixture-sample 2026-01-01T00:01:00Z "$fixture"
```

The `fcp.candidate-review-fixture/v1` contract requires all eight fields in the example. The candidate ID starts with `fixture-`. A selection requires matching candidate and intent, explicit `eligible`, `armed` state, `clear` hold, an unexpired window and a tick aged zero through three minutes. The JSON result contains `decision` and `action`. An eligible selection names the action; an ineligible or unknown case returns a null action. Reports of unknown or malformed input return exit code 2. An unsupported requested action or invalid invocation returns 64.

This command simulates fixture policy at a supplied time. It reads the inline fixture and writes its result to standard output. It has no scheduler, controller client calls, session lookup or dispatch step. The separate `autonext` health view continues to report host observations. A healthy status alone grants no eligibility.

Run the fixture regressions with `go test -count=1 -run '^TestOfflineCandidate' ./cmd/fcp`. They exercise the real CLI parser and count controller transport calls for selected, denied and unknown outcomes.

For a consumer review, enroll the native check below. On Linux run `python3 -I -B review/candidate-receipt.py "$(go env GOMODCACHE)" "$(go env GOCACHE)"` from a clean revision with the pinned Go dependencies cached. Give the trusted producer its own writable build cache. It runs the named selection suite in a disconnected network namespace and emits a `gatekit/v1` receipt with `pass`, `fail` or `unknown` and exit code 0, 1 or 2 respectively.

```json
{"id":"candidate-review","kind":"gatekit_receipt","producer":"fleet-control-rpc","checks":["autonext-candidate"]}
```

### Controller settings

| Component | Flag / Env | Description | Default |
|---|---|---|---|
| `fleet-controller` | `FCP_MULTIHOST=1` | Required safety gate to enable serving | disabled (exits `0`) |
| `fleet-controller` | `--cf-access-aud` / `FCP_CF_ACCESS_AUD` | Allowed Access JWT audience tags. With this, the team domain and the JWKS URL all empty, Access verification is off | empty (off) |
| `fleet-controller` | `--cf-access-team-domain` / `FCP_CF_ACCESS_TEAM_DOMAIN` | Access team domain (e.g. `example.cloudflareaccess.com`) | empty |
| `fleet-controller` | `--cf-access-tunnel-hosts` / `FCP_CF_ACCESS_TUNNEL_HOSTS` | Gated edge hostnames | `rpc.example.com` |
| mesh (`fleet-controller`, mesh tools) | `FLEET_EXCLUDED_HOST_PREFIXES` | Extra host-name prefixes the mesh never routes to or probes, comma or space separated; merged with the built-in generic list | built-in list only (the controller warns at start) |
| mesh (`fleet-controller`, mesh tools) | `FLEET_EXCLUDED_HOST_PREFIXES_FILE` | File with one excluded prefix per line (`#` comments). The last non-blank line must be exactly `# end` and the file must end with a newline; a leading UTF-8 BOM and CRLF line ends are accepted. If the file is named but unreadable, over 64 KiB, empty, malformed, cut off (no `# end`, no final newline) or has entries after `# end`, the controller refuses to start, the mesh treats every host as excluded and the relay refuses every probe | unset |
| `fleet-controller` | `--db` | SQLite state file | `$XDG_STATE_HOME/fleet-control-rpc/controller.sqlite`, else `~/.local/state/fleet-control-rpc/controller.sqlite` |
| `fcp` | `--url` / `FLEET_CONTROLLER_URL` | Target controller endpoint (`https://rpc.example.com` / `http://192.0.2.10:8080`) | `http://192.0.2.10:8080` |
| `fcp` | `--grpc` | Force gRPC over `h2c` (`http://`) or HTTP/2 (`https://`) | `false` |

Example exclusion file (the closing `# end` line is required):

```text
# one host-name prefix per line
example-fenced
# end
```

Two separate lists govern excluded hosts. The mesh and relay list (`internal/hostfence`) is the built-in generic prefixes plus the two settings above, and it decides which hosts the mesh routes to, messages, probes or dials. The controller list (`internal/controller/exclude`) is a compiled-in set of exact host names plus restricted-organisation markers with no configuration, and it decides which hosts the controller may place or launch on and what `/v1/hosts` reports as excluded. They are kept apart on purpose and neither can be loosened by the other.

### Optional integrations outside this repo

Some code paths shell out to tools, or read state files, from a separate harness that is not part of this repository. These are optional integrations with the owner's private tooling, and a stranger cannot install them. Each one is detected at run time, and the controller, `fcp` and the mesh tools work without them; the one limit is the last row, where a launch that holds `op://` references is refused unless `hg-secret` or `op-sa` is ready. What happens when one is absent, read from its call site:

| Tool or state | Used for | When absent |
|---|---|---|
| `hg-tier1` | collaboration conflict check (`internal/mesh/collab`) | not-ok with reason `tier1_failed` and an error; a conflict report with a non-zero exit still returns `CONFLICT` |
| `hg-provider-handoff` (`~/.local/bin`) | `fleet_handoff_verify` | error `UNSUPPORTED: ... owner unavailable` |
| `agy-http-wake` | waking a peer session | the wake call returns an error |
| `agy-mesh-worker-bridge` | extra delivery of a mailbox message to a swarm worker | the message is still stored in the durable mailbox; the relay logs `worker_bridge_skipped` (or `worker_bridge_failed` when it runs and fails) |
| `hg-codex-usage-gate.py` (`lib/` beside the launcher) | optional Codex quota canary in the host probe | the canary is not run and no reading is published, and the probe logs `codex_canary_skipped` once. The controller refuses a placement only when a host reports a canary of `fail`, so a missing reading does not block one (`internal/controller/place/tools.go:128-132`) |
| `hg-psi` and `hg-alloc` state files (`~/.local/state`) | capacity ranking in `internal/mesh/collab` | no observed capacity or allocation mode for a host, and the first miss logs `capacity_state_unreadable`; ranking falls back to what it has, and spot hosts report `capacity_sample_missing` |
| `hg-secret` | wrapping a launched command that needs secrets (`internal/agent`) | a launch whose environment holds `op://` references is refused before anything starts, with a reason, unless `hg-secret` or `op-sa` is ready on the host (the check is at `internal/agent/launch.go:434-442`, which asks `internal/probe/opsa.go`: `hg-secret` counts when its secrets file is in place, otherwise `op-sa` with `op` and its token); the wrapper is always put in front of such a command, so it never runs unwrapped |

### License

MIT — see [LICENSE](LICENSE) and [REUSE.toml](REUSE.toml).
