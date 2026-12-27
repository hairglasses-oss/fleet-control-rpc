# Failure modes

Each row names what the code does and the test that proves it. A row with no test says so in the Test column and is repeated under "Gaps". Test paths are relative to the repository root. Fixtures cannot show real load, real clocks or a real disk fault.

| Fault | What the system does | Test |
| --- | --- | --- |
| Controller restart | A new server on the same store file. Its first tick expires leases that outlived the TTL, but no running placement is settled. The first heartbeat afterwards renews the lease of each live unit under its own placement, and settles a job that ended during the outage from its exit receipt. The agent runs no stop, kill or start command across the outage. | `internal/controller/api/outage_replay_test.go` `TestControllerOutageReplay`; rows survive a reopen: `internal/controller/store/store_test.go` `TestReopenKeepsRows` |
| Network split: agent cannot reach the controller | The agent keeps writing its local heartbeat file, keeps the exit receipt, reports `degraded` then `unreachable` after 5 minutes, logs one alert and one recovery line, and leaves the running scope alone. | `TestControllerOutageReplay` (12 failed posts, one ALERT line, receipt kept until acknowledged) |
| Network split: leases expire while work still runs | Expiry retires the lease, not the process. The seat stays fenced while the placement is LAUNCHING, RUNNING or START_UNKNOWN. It frees only when the host reports the unit absent or a job exit receipt arrives. | `internal/controller/store/lease_fencing_test.go` `TestExpiredLaunchFencesCapacity`, `TestExpiredRunningFenceUntilAbsenceReconciled`, `TestExpiredFenceReleasedByJobExitReceipt`; a unit that returns is re-leased: `internal/controller/store/reconcile_test.go` `TestRenewReinsertsAliveUnitForExpiredLease`, `TestRenewReinsertsStartUnknownExpired` |
| Stale lease holder | A lease past its TTL moves to history. A renew cannot take a seat fenced by another operation. A renew never releases a lease. A placement that is RESERVED cannot start launching without a current matching lease. | `internal/controller/store/leases_test.go` `TestExpire`, `TestRenewNeverReleases`; `internal/controller/store/renew_fencing_test.go` `TestRenewExpiredCannotStealAnotherOperationFence`; `internal/controller/store/launch_admission_test.go` `TestReservedLaunchRequiresCurrentMatchingLease` |
| Probe cannot read a value | The label is `unknown:...` and satisfies no class. A missing heartbeat, stale labels, missing tool facts and an unreadable receipt each reject. A forbidden class on an unknown label rejects. Exceptions that do not reject: no tool canary reported, no load or PSI reading, unknown session count. | `internal/controller/place/place_test.go` `TestMatchClass`, `TestEligibleReasons`, `TestEligibleAlwaysOn`; `internal/controller/place/receipt_test.go` `TestReadReceiptTable`. No test row names the three exceptions as a group. |
| Unreadable HALT file | A HALT file that exists halts placement, even if its content is not JSON. A HALT path that cannot be read also refuses new placements and reports state `unknown`. Running work is not touched. | `internal/controller/api/halt_test.go` `TestFleetSteerHaltFile`, `TestHaltStopsNewPlacementsOnly` |
| Clock skew: agent clock | Lease times are stamped with the controller clock when the heartbeat is handled (`internal/controller/store/leases.go`, `Renew(ctx, hb, now)`). The agent time `hb.At` is not used for lease expiry. | No test. Gap. |
| Clock skew: backup receipt | A receipt time up to 5 minutes ahead of the controller reads as age 0. Further ahead is invalid. | `internal/controller/api/storebackup_test.go` `TestBackupOf` (row "clock skew inside the allowance reads age 0") |
| Clock skew: Access JWT | The verifier allows 30 s of skew on `exp` and `nbf` (`internal/controller/api/access.go`, `accessDefaultClockSkew`). An expired token is refused. | Expired token: `internal/controller/api/access_test.go` `TestAccessRedControlsRejectForgedExpiredWrongAUD`. The skew allowance itself has no test row. |
| Store corruption | No code detects a corrupt page beyond what SQLite reports when a query fails. | No test. Gap. |
| Backup restore | `fleet-controller --restore-drill` boots a copy read-only on loopback, builds no ticker, launcher or notifier, and serves only GET and HEAD. The controller reads backup receipts and marks an absent, unreadable, invalid or old one stale. | `cmd/fleet-controller/main_test.go` `TestRestoreDrillServesReadOnly`, `TestRestoreDrillRefusesNonLoopback`, `TestServeDrillBuildsNoBackgroundParts`; `internal/controller/api/storebackup_test.go` `TestBackupObservedJSON`, `TestBackupUnreadable` |
| Double placement: two requests, one seat | A placement that already holds a lease is refused (`ErrConflict`). Concurrent acquires on one host do not hand out the same seat. A gang that loses a race rolls back whole. A stale queue claim and concurrent queue passes launch once. | `internal/controller/store/leases_test.go` `TestAcquireErrors`, `TestAcquireConcurrent`; `internal/controller/api/gang_test.go` `TestGangAcquireRaceFailsWhole`; `internal/controller/api/queue_test.go` `TestQueueStaleClaimAndConcurrentPassesLaunchOnce` |
| Double placement: one placement id on two hosts | When two hosts with fresh heartbeats both list the same placement id as an active unit, the controller records a duplicate and counts it. It does not stop either copy. | `internal/controller/api/dupplacement_test.go` `TestDuplicatePlacementDetection` |

## Gaps

1. Agent clock skew has no test.
2. Store corruption has no test and no detection beyond SQLite errors.
3. The Access JWT skew allowance has no test row.
4. The three deny-on-unknown exceptions are tested one by one in the place tests, not as a named group.
5. This repository contains no script that makes a backup or restores one. The controller reads backup receipts written by an external job (see [RUNBOOK.md](RUNBOOK.md)).

## Limits

- Duplicate-placement records are in memory and are lost on restart.
- The outage test uses a simulated systemd and an in-process transport, so it shows the logic and not real timing or real dropped connections.
- Two controllers on one store file is not a covered case.

## Next

[threat-model.md](threat-model.md) for who may call what, [RUNBOOK.md](RUNBOOK.md) for operation.
