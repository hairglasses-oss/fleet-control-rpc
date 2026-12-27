# Design

This document says what the controller decides, how it stores that, and where each piece lives. Every statement names the file that backs it. The next document, [failure-modes.md](failure-modes.md), lists what happens when parts fail and which test proves it.

## Problem

A small fleet of workstations runs long AI coding agent sessions. Each session holds provider quota and competes for CPU and memory on its host. The controller has to answer one question: may this request run on this host now. A wrong yes loses hours of work (the host is draining, out of memory, or never proved it was healthy). A wrong no costs only a retry. So the design leans to no.

## Constraints

- One controller process and one writer. State lives in one SQLite file (`internal/controller/store/store.go`: the pool is capped at one connection, writes run in `BEGIN IMMEDIATE`, WAL mode, 15 s busy timeout).
- Hosts are few. Each runs an agent that heartbeats every 30 s (`internal/agent/types.go`, `HeartbeatEvery`) and runs work in systemd user scopes.
- The controller never sees a secret value. It carries references; the host resolves them (see [threat-model.md](threat-model.md)).
- Placement must be testable without a fleet: probes read through one interface and the clock is a parameter (`internal/controller/place/place.go` header).

## Design

### Placement: pure functions over a snapshot

`place.EligibleLimited` takes one host snapshot, a request, a clock value and a verification receipt, and returns a candidate with every failing reason, not only the first (`internal/controller/place/place.go`). The checks run in a fixed order: placement exclusion, host state, maintenance window, verification receipt, host tag, label presence and freshness, heartbeat age, requested classes, tool facts, secret route, free seat, host pressure, session cap. `Rank` then orders only the eligible hosts by a fixed total rule (preferred host, always-on host for long runs, more free seats, lower load per CPU, host id), so the same inputs choose the same host (`place.go`, `Rank`).

### Three-outcome checks

A check can pass, fail, or be unable to run. Unable to run denies. A label whose value starts with `unknown:` satisfies no class (`place.go`, `MatchClass`). A missing heartbeat, stale labels, an unreadable or stale receipt, and a missing or unknown tool fact each add a rejection reason. Three checks do not follow this rule on purpose, and the code says so: a failed tool canary rejects but a missing canary does not (`place/tools.go:128-132`); a missing load or PSI reading is not a rejection (`place.go:394-403`); an unknown session count is recorded as `sessions_unknown` (`place.go:404-416`).

### Leases, epochs and fencing

A seat is a row in `fleet_host_seats`. A lease is a row in `fleet_host_leases` for one (host, seat) pair (`internal/controller/store/leases.go`).

- `Acquire` takes the lowest free, non-retired seat, sets the epoch to the seat's last epoch plus one (`fleet_lease_epochs`), sets the placement to RESERVED, all in one transaction. A placement that already holds a lease is refused (`leases.go`, `acquireSeat`).
- The lease TTL is 90 s (`model.LeaseTTL`). A heartbeat renews the lease of each active unit that matches by unit name and placement id (`Renew`). `Expire` moves a lease past its TTL into `fleet_lease_history` with reason `expired`.
- RESERVED to LAUNCHING needs one current, unexpired lease whose placement, host, seat and unit match, in the same transaction; otherwise the call fails with `ErrEpochFenced` (`store/placements.go:286-296`).
- An expired lease does not free its seat. `availableSeatPredicate` keeps the seat fenced while its placement is LAUNCHING, RUNNING or START_UNKNOWN, until the host reports the unit absent or a job exit receipt settles it (`leases.go`, comment on `availableSeatPredicate`).
- If a unit comes back alive under its own placement id after its lease expired, the next heartbeat reinserts a lease for that placement with a higher epoch (`Renew`, the `byExpired` branch). It never renews under a different placement.
- Gang placement takes one seat per member in one transaction and rolls back all of them if one fails (`AcquireGang`).

What the epoch is: a counter, unique per seat, increasing on every grant. It is stored on the lease and on its history row. No code compares an epoch sent by a caller; the checks key on placement id, unit name and lease time. The word "fencing" in this repository means the seat fence and the launch check above, not a token checked by a downstream service.

### The ledger

`ledger.RowFor` builds one row for a placement that has ended. It is a pure function. The row holds identities, label values, times and numbers; it never holds a command line, environment value or path (`internal/controller/ledger/ledger.go`, package comment). The nominal cost rate is `nil` when the host class is not in the rate table, never zero (`ledger.Rate`).

### Single writer and ticks

Every store method is serialised through one connection. A periodic tick expires leases, runs the queue and enforces deadlines (`internal/controller/tick`). The controller refuses to serve unless `FCP_MULTIHOST=1`, and a `HALT` file or store flag stops new placements without touching running work (`cmd/fleet-controller/main.go`, `internal/controller/api/halt_test.go`).

## Alternatives considered

| Alternative | Verdict | Evidence |
| --- | --- | --- |
| Keep the controller exclusion list only in the host registry | Rejected | `internal/controller/exclude/exclude.go` header: a safety stop must not depend on another repository's edit, so the list is compiled in and the registry can only add exclusions. |
| Treat a NULL seat on a legacy placement as seat zero | Rejected | `leases.go`, comment on `availableSeatPredicate`: no association fences the whole host rather than guessing. |
| Let an expired lease free its seat | Rejected | `leases.go`, `Expire` comment and `TestExpiredLaunchFencesCapacity`: expiry retires the lease, not the process. |
| A separate database server, a consensus store, or an external lock service | Not evaluated | No document or code in this repository compares them. |
| Several controller replicas | Not evaluated | The store is single-writer by design; nothing here tests two controllers on one file. |
| Epoch tokens checked by the launched work | Not evaluated | Not implemented; see Limits. |

## Limits

- One controller, one SQLite file. There is no failover; a restart is covered by the outage test, a second live controller is not.
- Lease and ledger times come from the controller clock. See [failure-modes.md](failure-modes.md) for clock faults.
- The epoch is not checked by anything outside the store. A process that keeps running after its lease expires is detected by the seat fence and by duplicate-placement detection, not stopped by a token.
- Duplicate-placement detection is held in controller memory and is lost on restart (`internal/controller/api/dupplacement.go`).
- The three exceptions to deny-on-unknown are listed above.
- The cost rates in the ledger are nominal and for relative placement, not accounting (`ledger.go`).

## Next

[failure-modes.md](failure-modes.md) for faults and tests, [threat-model.md](threat-model.md) for trust, [RUNBOOK.md](RUNBOOK.md) for operation.
