package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// migrateDeadline adds fleet_placements.deadline_at: a renewed session deadline, NULL until the
// first renewal. Nullable and named by no earlier statement, like stop_json.
func migrateDeadline(ctx context.Context, db *sql.DB) error {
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
		has = has || name == "deadline_at"
		return nil
	})
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE fleet_placements ADD COLUMN deadline_at TEXT`)
	return err
}

// RenewDeadline sets a RUNNING agent placement's deadline_at to at, only when
// at is later than after (the effective deadline the caller read) and later
// than any stored deadline_at, so a renewal never moves a deadline earlier
// and two racing renewals cannot undo each other. ErrNotFound: no row;
// ErrBadState: not a RUNNING agent; ErrConflict: at would not extend it, or
// the placement carries a stop block (in flight or ended unproven).
func (s *Store) RenewDeadline(ctx context.Context, id string, at, after time.Time) error {
	if !at.After(after) {
		return fmt.Errorf("placement %q: deadline %s does not extend %s: %w", id, ts(at), ts(after), model.ErrConflict)
	}
	return s.withTx(ctx, func(tx queryer) error {
		var kind, state string
		var cur, stop sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT kind, state, deadline_at, stop_json FROM fleet_placements WHERE placement_id=?`, id).Scan(&kind, &state, &cur, &stop)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("placement %q: %w", id, model.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if kind != agent.KindAgent || state != model.PlRunning {
			return fmt.Errorf("placement %q is a %s in %s: %w", id, kind, state, model.ErrBadState)
		}
		if stop.Valid && stop.String != "" {
			// A stop in flight, or one that ended unproven: renewing would
			// race the ladder or clear the overdue alert for an unresolved
			// stop.
			return fmt.Errorf("placement %q carries a stop block: %w", id, model.ErrConflict)
		}
		stored, err := parseNullTS(cur)
		if err != nil {
			return err
		}
		if stored != nil && !at.After(*stored) {
			return fmt.Errorf("placement %q: deadline %s does not extend %s: %w", id, ts(at), ts(*stored), model.ErrConflict)
		}
		_, err = tx.ExecContext(ctx, `UPDATE fleet_placements SET deadline_at=? WHERE placement_id=?`, ts(at), id)
		return err
	})
}

// BeginDeadlineStop records the REQUESTED block of a controller deadline stop
// in one transaction that re-checks the row as it is now, not as the
// pass listed it: a RUNNING agent with a host, no stop block of any kind, and
// an effective deadline (deadline_at, else started_at + 12 h) at or before
// now. So a renewal or an operator stop that lands after the pass listed the
// placement wins. ErrConflict when it is no longer due or carries a stop;
// ErrNotFound: no row.
func (s *Store) BeginDeadlineStop(ctx context.Context, id string, sb model.StopBlock, now time.Time) error {
	b, err := json.Marshal(sb)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx queryer) error {
		var kind, state string
		var hid, started, deadline, stop sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT kind, state, hid, started_at, deadline_at, stop_json FROM fleet_placements WHERE placement_id=?`, id).
			Scan(&kind, &state, &hid, &started, &deadline, &stop)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("placement %q: %w", id, model.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if kind != agent.KindAgent || state != model.PlRunning || hid.String == "" {
			return fmt.Errorf("placement %q is a %s in %s: %w", id, kind, state, model.ErrConflict)
		}
		if stop.Valid && stop.String != "" {
			return fmt.Errorf("placement %q carries a stop block: %w", id, model.ErrConflict)
		}
		st, err := parseNullTS(started)
		if err != nil {
			return err
		}
		dl, err := parseNullTS(deadline)
		if err != nil {
			return err
		}
		p := model.Placement{Kind: kind, State: state, StartedAt: st, DeadlineAt: dl}
		if !p.PastDeadline(now) {
			return fmt.Errorf("placement %q is not past its deadline: %w", id, model.ErrConflict)
		}
		_, err = tx.ExecContext(ctx, `UPDATE fleet_placements SET stop_json=? WHERE placement_id=?`, string(b), id)
		return err
	})
}
