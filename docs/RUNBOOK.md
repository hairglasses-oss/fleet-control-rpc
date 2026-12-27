# Runbook

Commands here were run in a scratch directory on a Linux host with Go 1.27.5 and `sqlite3` installed, against the three-host test registry, on loopback. They show the commands work; they do not show behaviour under load or on a real fleet. Replace `./local.sqlite` and the paths with your own.

## Start

```sh
go build -o bin/fleet-controller ./cmd/fleet-controller < /dev/null
go build -o bin/fcp ./cmd/fcp < /dev/null

FCP_MULTIHOST=1 ./bin/fleet-controller --listen 127.0.0.1:8080 --dev-whois node-1 \
  --db ./local.sqlite --registry internal/controller/registry/testdata/hosts3.yaml < /dev/null &

./bin/fcp --url http://127.0.0.1:8080 --grpc healthz < /dev/null
```

Expected: `healthz: ok=true` and the log line `listening on 127.0.0.1:8080 (FCP_MULTIHOST=1, h2c enabled)`.

- Without `FCP_MULTIHOST=1` the controller prints a notice and exits 0. That is a safety gate, not a failure.
- `--dev-whois` is for loopback tests only. A real deployment uses the tailnet identity lookup; see [threat-model.md](threat-model.md).
- With neither `FLEET_EXCLUDED_HOST_PREFIXES` nor `FLEET_EXCLUDED_HOST_PREFIXES_FILE` set, the controller warns and applies only the built-in generic exclusions. A named but unreadable or malformed file stops start-up with exit 1 (README, "Controller settings").

## Stop

Send SIGTERM or SIGINT, or press Ctrl-C. The controller logs `stopped` and exits 0. Running agent sessions are not touched: they run in systemd user scopes on their hosts, and their leases expire after 90 s without a heartbeat and then stay fenced (see [failure-modes.md](failure-modes.md)).

To stop new placements without stopping the controller: `./bin/fcp halt --ttl-s 3600 --reason "maintenance"`, and `./bin/fcp halt --clear` to resume. `./bin/fcp halt` alone reads the state. A harness HALT file named by `--fleet-steer-halt-file` also refuses placements and is never removed by `halt --clear`.

## Back up the store

This repository has no backup command. `cmd/fcp/storebackup.go` only prints the age of a backup receipt that the controller reads from `backup-latest.json` and `backup-drill-latest.json` (`internal/controller/api/storebackup.go`). The job that writes those receipts is outside this repository.

The store is one SQLite file in WAL mode, so do not copy the file while the controller runs. A consistent copy with the SQLite shell, tested against a running controller:

```sh
sqlite3 ./local.sqlite ".backup './backup.sqlite'"
sqlite3 ./backup.sqlite "PRAGMA integrity_check;"
```

The second command printed `ok` when it was run. Record the SHA-256 of the copy with `sha256sum`. The controller treats a receipt as stale after 2 hours for a backup and after 8 days for a drill (`storebackup.go`, `backupFreshFor`, `drillFreshFor`).

## Restore

1. Stop the controller (above).
2. Prove the copy first. Boot it read-only on loopback:

   ```sh
   FCP_MULTIHOST=1 ./bin/fleet-controller --restore-drill --listen 127.0.0.1:8081 \
     --db ./backup.sqlite --backup-receipt-dir . < /dev/null &
   curl -s http://127.0.0.1:8081/v1/hosts
   ```

   The drill answers GET and HEAD only. `POST /v1/halt` returned 405 with `{"error":"restore drill: read-only"}`. It starts no ticker, launcher or notifier. A non-loopback `--listen` is refused (`cmd/fleet-controller/main_test.go`, `TestRestoreDrillRefusesNonLoopback`). Use `curl` against the drill: `fcp --grpc hosts` against it returned `405 Method Not Allowed`, because gRPC calls are POST requests. Plain `fcp` verbs without `--grpc` were not tried against a drill.
3. Stop the drill. Put the copy at the controller's `--db` path and start the controller as above.
4. Expect every lease older than 90 s to expire on the first tick and placements to stay in their state. Hosts that heartbeat again renew the leases of units that are still alive (`TestControllerOutageReplay`).

Duplicate-placement records are in memory and start empty after a restore.

## When a placement is refused

A refusal reads `placement FAILED: no eligible host`. The reason for each host is stored with the placement:

```sh
./bin/fcp --url http://127.0.0.1:8080 placements
./bin/fcp --url http://127.0.0.1:8080 --json placements
```

Read `decision.candidates[].reasons` and `cause`. On the test registry, each host showed reasons such as `excluded: ...`, `state unverified`, `receipt missing`, `tag unknown`, `label cpu missing`, `heartbeat stale` and `no free seat`. What each means and where to look:

| Reason | Check |
| --- | --- |
| `excluded: ...` | The host is under the placement exclusion. See `internal/controller/exclude/exclude.go`. No request can override it. |
| `state ...` | The host is draining, offline or unverified. `./bin/fcp hosts`, then `undrain` if it was drained on purpose. |
| `unverified`, receipt reasons | The host has no fresh passing verification receipt in the `--receipts` directory (`<dir>/<hid>/latest.json`). Receipts older than 7 days are not accepted (`model.ReceiptMaxAge`). |
| `heartbeat stale` | No heartbeat within 90 s. Check the host agent and the network path to the controller. |
| `labels stale ...`, `label X missing` | The probe report is older than 3 minutes or lacks the axis. Check the host agent. |
| `class X=Y not met (...)`, `... unknown` | The host does not have the requested class, or the probe could not measure it. |
| `no free seat` | All seats hold a lease, or an expired lease still fences a seat. Wait for the unit to end or be reported absent. |
| `host pressure: ...` | Load per CPU or CPU pressure is above the limit. |
| `tool ...`, `op:// env: ...` | Tool facts are absent, stale, or the secret route is not ready on the host. |
| `maintenance ...` | A maintenance window covers the host. |

If every host fails on the same reason, suspect the controller side: a HALT (`fcp halt`) or a missing receipts directory.

## Next

[DESIGN.md](DESIGN.md) for why these checks exist.
