package store

import (
	"context"
	"database/sql"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// End reasons a placement row carries once it has ended. A job's exit receipt decides the value; without one, the
// reason Release was given stands ("unit_absent", "stopped", "preempted" ...).
const (
	EndMaxRuntime = "max_runtime" // the scope hit RuntimeMaxSec (request.max_runtime_s): systemd Result "timeout"
	EndOOMKill    = "oom_kill"    // the kernel or systemd-oomd killed the scope: Result "oom-kill"
	EndExited     = "exited"      // the command exited with a code of its own
	EndStopped    = "stopped"     // POST /v1/placements/{id}/stop or a cancel ended it
	EndPreempted  = "preempted"
)

// migrateEndReason adds fleet_placements.end_reason. Nullable and named by no
// pre-existing statement, so an older controller on the same file keeps
// working and simply never sees the field (same pattern as stop_json).
func migrateEndReason(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(fleet_placements)`)
	if err != nil {
		return err
	}
	has := false
	err = collect(rows, func() error {
		var id, nn, pk int
		var name, typ string
		var def any
		if err := rows.Scan(&id, &name, &typ, &nn, &def, &pk); err != nil {
			return err
		}
		has = has || name == "end_reason"
		return nil
	})
	if err != nil || has {
		return err
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE fleet_placements ADD COLUMN end_reason TEXT`)
	return err
}

// receiptEndReason is why a job ended, from its first exit receipt. A stop or
// preemption that already ended the row keeps that reason; otherwise systemd's
// verdict on the scope (sent with the receipt) beats the signal, which beats
// "exited". A command that exits 129 on its own therefore reads "exited", and
// one killed at max_runtime_s reads "max_runtime" whatever its exit code.
func receiptEndReason(state string, r accounting.ExitReceipt) string {
	switch state {
	case model.PlCancelled:
		return EndStopped
	case model.PlPreempted:
		return EndPreempted
	}
	switch r.ScopeResult {
	case "":
	case "timeout":
		return EndMaxRuntime
	case "oom-kill":
		return EndOOMKill
	case "success":
	default:
		return "scope_failed:" + r.ScopeResult
	}
	if r.Signal != "" {
		return "signal:" + r.Signal
	}
	return EndExited
}
