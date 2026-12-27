package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// migrateStop adds fleet_placements.stop_json.
// Like queue_json it is nullable and no pre-existing statement names it, so a
// controller built before it keeps working on the same file and simply never
// sees a stop block. No CHECK constraint changes.
func migrateStop(ctx context.Context, db *sql.DB) error {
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
		has = has || name == "stop_json"
		return nil
	})
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE fleet_placements ADD COLUMN stop_json TEXT`)
	return err
}

// stoppableState reports whether a placement in state may be stopped: it has
// entered the launch path and has not ended. QUEUED has nothing to stop
// (DELETE cancels it); RESERVED has not launched yet.
func stoppableState(state string) bool {
	switch state {
	case model.PlLaunching, model.PlRunning, model.PlStartUnknown:
		return true
	}
	return false
}

// BeginStop records the REQUESTED block of a new stop, in one transaction that
// also checks the row: it must be LAUNCHING, RUNNING or START_UNKNOWN with a
// chosen host (ErrBadState otherwise) and must have no stop in flight
// (ErrConflict). A previous stop that ended UNKNOWN or CONFIRMED, or one whose
// deadline passed, does not block a new one. ErrNotFound: no such row.
func (s *Store) BeginStop(ctx context.Context, id string, sb model.StopBlock, now time.Time) error {
	b, err := json.Marshal(sb)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx queryer) error {
		var state string
		var hid, raw sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT state, hid, stop_json FROM fleet_placements WHERE placement_id=?`, id).Scan(&state, &hid, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("placement %q: %w", id, model.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if !stoppableState(state) || hid.String == "" {
			return fmt.Errorf("placement %q is %s: %w", id, state, model.ErrBadState)
		}
		if raw.Valid && raw.String != "" {
			var cur model.StopBlock
			if err := json.Unmarshal([]byte(raw.String), &cur); err != nil {
				return fmt.Errorf("store: placement %q stop_json: %w", id, err)
			}
			if cur.InFlight(now) {
				return fmt.Errorf("placement %q has a stop in flight: %w", id, model.ErrConflict)
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE fleet_placements SET stop_json=? WHERE placement_id=?`, string(b), id)
		return err
	})
}

// UpdateStop rewrites the stop block, only while the stored block is the same
// stop (equal requested_at): a stop that was superseded after its deadline can
// no longer overwrite its successor. ErrConflict otherwise; ErrNotFound: no row.
func (s *Store) UpdateStop(ctx context.Context, id string, sb model.StopBlock) error {
	b, err := json.Marshal(sb)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx queryer) error {
		var raw sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT stop_json FROM fleet_placements WHERE placement_id=?`, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("placement %q: %w", id, model.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if !raw.Valid || raw.String == "" {
			return fmt.Errorf("placement %q has no stop block: %w", id, model.ErrConflict)
		}
		var cur model.StopBlock
		if err := json.Unmarshal([]byte(raw.String), &cur); err != nil {
			return fmt.Errorf("store: placement %q stop_json: %w", id, err)
		}
		if !cur.RequestedAt.Equal(sb.RequestedAt) {
			return fmt.Errorf("placement %q stop was superseded: %w", id, model.ErrConflict)
		}
		_, err = tx.ExecContext(ctx, `UPDATE fleet_placements SET stop_json=? WHERE placement_id=?`, string(b), id)
		return err
	})
}
