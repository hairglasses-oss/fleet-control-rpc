package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const placementCols = `placement_id, kind, request_json, hid, slot_index, unit, account_run_id, state,
 decision_json, launch_json, created_at, started_at, ended_at, exit_code, queue_json, stop_json, deadline_at, end_reason`

// isTerminal reports whether a placement state is final.
func isTerminal(state string) bool {
	switch state {
	case model.PlExited, model.PlFailed, model.PlPreempted, model.PlCancelled:
		return true
	}
	return false
}

// allowedTransition is the SetPlacementState table. A same-state
// move is allowed only for LAUNCHING (attaching a launch result).
func allowedTransition(from, to string) bool {
	switch from {
	case model.PlQueued:
		return to == model.PlReserved
	case model.PlReserved:
		return to == model.PlLaunching
	case model.PlLaunching:
		return to == model.PlLaunching || to == model.PlRunning || to == model.PlStartUnknown || to == model.PlFailed
	case model.PlStartUnknown:
		return to == model.PlRunning
	}
	return false
}

// releaseState maps a Release reason to the terminal placement state.
func releaseState(reason string) string {
	switch reason {
	case "exited", "unit_absent":
		return model.PlExited
	case "failed":
		return model.PlFailed
	case "preempted":
		return model.PlPreempted
	case "cancelled", "stopped":
		return model.PlCancelled
	}
	return model.PlFailed
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func scanPlacement(r rowScanner) (model.Placement, error) {
	var p model.Placement
	var reqJSON, decJSON, created string
	var hid, unit, acct, launch, started, ended, queue, stop, deadline, endReason sql.NullString
	var slot, exit sql.NullInt64
	if err := r.Scan(&p.PlacementID, &p.Kind, &reqJSON, &hid, &slot, &unit, &acct, &p.State,
		&decJSON, &launch, &created, &started, &ended, &exit, &queue, &stop, &deadline, &endReason); err != nil {
		return model.Placement{}, err
	}
	p.EndReason = endReason.String
	if err := json.Unmarshal([]byte(reqJSON), &p.Request); err != nil {
		return model.Placement{}, fmt.Errorf("store: placement %q request_json: %w", p.PlacementID, err)
	}
	if err := json.Unmarshal([]byte(decJSON), &p.Decision); err != nil {
		return model.Placement{}, fmt.Errorf("store: placement %q decision_json: %w", p.PlacementID, err)
	}
	if launch.Valid && launch.String != "" {
		var lr agent.LaunchResult
		if err := json.Unmarshal([]byte(launch.String), &lr); err != nil {
			return model.Placement{}, fmt.Errorf("store: placement %q launch_json: %w", p.PlacementID, err)
		}
		p.Launch = &lr
	}
	if queue.Valid && queue.String != "" {
		var qb model.QueueBlock
		if err := json.Unmarshal([]byte(queue.String), &qb); err != nil {
			return model.Placement{}, fmt.Errorf("store: placement %q queue_json: %w", p.PlacementID, err)
		}
		p.Queue = &qb
	}
	if stop.Valid && stop.String != "" {
		var sb model.StopBlock
		if err := json.Unmarshal([]byte(stop.String), &sb); err != nil {
			return model.Placement{}, fmt.Errorf("store: placement %q stop_json: %w", p.PlacementID, err)
		}
		p.Stop = &sb
	}
	p.Hid = hid.String
	p.Unit = unit.String
	p.AccountRunID = acct.String
	if slot.Valid {
		v := int(slot.Int64)
		p.SlotIndex = &v
	}
	if exit.Valid {
		v := int(exit.Int64)
		p.ExitCode = &v
	}
	var err error
	if p.CreatedAt, err = parseTS(created); err != nil {
		return model.Placement{}, err
	}
	if p.StartedAt, err = parseNullTS(started); err != nil {
		return model.Placement{}, err
	}
	if p.EndedAt, err = parseNullTS(ended); err != nil {
		return model.Placement{}, err
	}
	if p.DeadlineAt, err = parseNullTS(deadline); err != nil {
		return model.Placement{}, err
	}
	return p, nil
}

// CreatePlacement inserts a placement in QUEUED or RESERVED.
func (s *Store) CreatePlacement(ctx context.Context, p model.Placement) error {
	if p.State != model.PlQueued && p.State != model.PlReserved {
		return fmt.Errorf("placement %q create in state %q: %w", p.PlacementID, p.State, model.ErrBadState)
	}
	if p.PlacementID == "" {
		return fmt.Errorf("store: CreatePlacement: empty placement id")
	}
	kind := p.Kind
	if kind == "" {
		kind = p.Request.Kind
	}
	if kind != agent.KindAgent && kind != agent.KindJob {
		return fmt.Errorf("store: CreatePlacement: kind %q is not agent or job", kind)
	}
	created := p.CreatedAt
	if created.IsZero() {
		created = p.Decision.At
	}
	if created.IsZero() {
		return fmt.Errorf("store: CreatePlacement: created_at required")
	}
	if p.Request.SpendBinding != nil {
		if err := p.Request.SpendBinding.Validate(); err != nil {
			return err
		}
	}
	reqJSON, err := json.Marshal(p.Request)
	if err != nil {
		return err
	}
	decJSON, err := json.Marshal(p.Decision)
	if err != nil {
		return err
	}
	var launchJSON any
	if p.Launch != nil {
		b, err := json.Marshal(p.Launch)
		if err != nil {
			return err
		}
		launchJSON = string(b)
	}
	var queueJSON any
	if p.Queue != nil {
		b, err := json.Marshal(p.Queue)
		if err != nil {
			return err
		}
		queueJSON = string(b)
	}
	return s.withTx(ctx, func(q queryer) error {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM fleet_placements WHERE placement_id=?`, p.PlacementID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("placement %q: %w", p.PlacementID, model.ErrConflict)
		}
		_, err := q.ExecContext(ctx, `INSERT INTO fleet_placements (placement_id, kind, request_json, hid, slot_index, unit,
 account_run_id, state, decision_json, launch_json, created_at, started_at, ended_at, exit_code, queue_json)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.PlacementID, kind, string(reqJSON), nilIfEmpty(p.Hid), nullInt(p.SlotIndex), nilIfEmpty(p.Unit),
			nilIfEmpty(p.AccountRunID), p.State, string(decJSON), launchJSON, ts(created),
			nullTS(p.StartedAt), nullTS(p.EndedAt), nullInt(p.ExitCode), queueJSON)
		if err != nil {
			return err
		}
		if b := p.Request.SpendBinding; b != nil {
			var count int
			if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM fleet_provider_spend WHERE provider=? AND account_slot=? AND session_id=?`, b.Provider, b.AccountSlot, b.SessionID).Scan(&count); err != nil {
				return err
			}
			if count != 0 {
				return model.ErrConflict
			}
			_, err = q.ExecContext(ctx, `INSERT INTO fleet_provider_spend(placement_id,provider,account_slot,session_id) VALUES(?,?,?,?)`, p.PlacementID, b.Provider, b.AccountSlot, b.SessionID)
		}
		return err
	})
}

// Placement returns one placement row.
func (s *Store) Placement(ctx context.Context, placementID string) (model.Placement, error) {
	p, err := scanPlacement(s.db.QueryRowContext(ctx, "SELECT "+placementCols+" FROM fleet_placements WHERE placement_id=?", placementID))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Placement{}, fmt.Errorf("placement %q: %w", placementID, model.ErrNotFound)
	}
	return p, err
}

// Placements lists placements (all states when states is empty), newest
// created first; limit <= 0 means 200.
func (s *Store) Placements(ctx context.Context, states []string, limit int) ([]model.Placement, error) {
	if limit <= 0 {
		limit = 200
	}
	query := "SELECT " + placementCols + " FROM fleet_placements"
	var args []any
	if len(states) > 0 {
		marks := make([]string, len(states))
		for i, st := range states {
			marks[i] = "?"
			args = append(args, st)
		}
		query += " WHERE state IN (" + strings.Join(marks, ",") + ")"
	}
	query += " ORDER BY created_at DESC, placement_id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out := []model.Placement{}
	err = collect(rows, func() error {
		p, err := scanPlacement(rows)
		if err != nil {
			return err
		}
		out = append(out, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetPlacementState applies one allowed transition (see allowedTransition).
// RUNNING stamps started_at when unset, FAILED stamps ended_at, a non-nil
// launch is stored and fills an empty unit. The lease is never touched.
// RESERVED -> LAUNCHING additionally requires a current matching lease in the
// same transaction: an expired reservation is not authority to dispatch work.
func (s *Store) SetPlacementState(ctx context.Context, placementID, state string, now time.Time, launch *agent.LaunchResult) error {
	var launchJSON any
	unit := ""
	if launch != nil {
		b, err := json.Marshal(launch)
		if err != nil {
			return err
		}
		launchJSON = string(b)
		unit = launch.Unit
	}
	return s.withTx(ctx, func(q queryer) error {
		var cur string
		err := q.QueryRowContext(ctx, `SELECT state FROM fleet_placements WHERE placement_id=?`, placementID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("placement %q: %w", placementID, model.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if !allowedTransition(cur, state) {
			return fmt.Errorf("placement %q: %s -> %s: %w", placementID, cur, state, model.ErrBadState)
		}
		if cur == model.PlReserved && state == model.PlLaunching {
			leases, err := queryLeases(ctx, q, `WHERE placement_id=? AND released_at IS NULL
AND EXISTS (SELECT 1 FROM fleet_placements p WHERE p.placement_id=fleet_host_leases.placement_id
 AND p.hid=fleet_host_leases.hid AND p.slot_index=fleet_host_leases.slot_index
 AND p.unit=fleet_host_leases.unit)`, placementID)
			if err != nil {
				return err
			}
			if len(leases) != 1 || leases[0].Expired(now) {
				return fmt.Errorf("placement %q has no current matching launch lease: %w", placementID, model.ErrEpochFenced)
			}
		}
		_, err = q.ExecContext(ctx, `UPDATE fleet_placements SET state=?,
 started_at = CASE WHEN ?='RUNNING' AND started_at IS NULL THEN ? ELSE started_at END,
 ended_at = CASE WHEN ?='FAILED' THEN ? ELSE ended_at END,
 launch_json = COALESCE(?, launch_json),
 unit = CASE WHEN ?<>'' AND (unit IS NULL OR unit='') THEN ? ELSE unit END
WHERE placement_id=?`,
			state, state, ts(now), state, ts(now), launchJSON, unit, unit, placementID)
		return err
	})
}

// Release frees the lease held by the placement (if any) and then ends the
// placement. The lease release is committed even when the placement is
// already terminal (ErrBadState) or missing (ErrNotFound): a state error must
// never leave a lease held.
func (s *Store) Release(ctx context.Context, placementID, reason string, exitCode *int, now time.Time) error {
	if reason == "" {
		reason = "released"
	}
	var after error
	err := s.withTx(ctx, func(q queryer) error {
		leases, err := queryLeases(ctx, q, "WHERE placement_id=?", placementID)
		if err != nil {
			return err
		}
		for _, l := range leases {
			if _, err := releaseLease(ctx, q, l, reason, now); err != nil {
				return err
			}
		}
		var cur string
		err = q.QueryRowContext(ctx, `SELECT state FROM fleet_placements WHERE placement_id=?`, placementID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			after = fmt.Errorf("placement %q: %w", placementID, model.ErrNotFound)
			return nil
		}
		if err != nil {
			return err
		}
		if isTerminal(cur) {
			after = fmt.Errorf("placement %q already %s: %w", placementID, cur, model.ErrBadState)
			return nil
		}
		// end_reason is the Release reason ("unit_absent", "stopped", ...); a
		// job's exit receipt arriving later replaces it (RecordJobExit).
		_, err = q.ExecContext(ctx, `UPDATE fleet_placements SET state=?, ended_at=?, exit_code=?, end_reason=? WHERE placement_id=?`,
			releaseState(reason), ts(now), nullInt(exitCode), reason, placementID)
		return err
	})
	if err != nil {
		return err
	}
	return after
}
