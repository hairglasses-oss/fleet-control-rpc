package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// migrateMaintenance creates the maintenance-window table.
// Idempotent; no statement of an older controller names it.
func migrateMaintenance(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fleet_maintenance (
  id           TEXT PRIMARY KEY,
  hid          TEXT NOT NULL,
  start_at     TEXT NOT NULL,
  end_at       TEXT NOT NULL,
  reason       TEXT NOT NULL,
  drain_lead_s INTEGER NOT NULL,
  notify       INTEGER NOT NULL,
  created_by   TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  cancelled_at TEXT,
  cancelled_by TEXT,
  drained_at   TEXT,
  drain_owned  INTEGER NOT NULL DEFAULT 0,
  released_at  TEXT,
  release_note TEXT
)`)
	return err
}

const maintCols = `id, hid, start_at, end_at, reason, drain_lead_s, notify, created_by, created_at,
  cancelled_at, cancelled_by, drained_at, drain_owned, released_at, release_note`

func scanMaint(sc interface{ Scan(...any) error }) (model.MaintenanceWindow, error) {
	var m model.MaintenanceWindow
	var start, end, created string
	var notify, owned int
	var cancelled, cancelledBy, drained, released, note sql.NullString
	if err := sc.Scan(&m.ID, &m.Hid, &start, &end, &m.Reason, &m.DrainLeadS, &notify, &m.CreatedBy, &created,
		&cancelled, &cancelledBy, &drained, &owned, &released, &note); err != nil {
		return m, err
	}
	var err error
	if m.Start, err = parseTS(start); err != nil {
		return m, err
	}
	if m.End, err = parseTS(end); err != nil {
		return m, err
	}
	if m.CreatedAt, err = parseTS(created); err != nil {
		return m, err
	}
	if m.CancelledAt, err = parseNullTS(cancelled); err != nil {
		return m, err
	}
	if m.DrainedAt, err = parseNullTS(drained); err != nil {
		return m, err
	}
	if m.ReleasedAt, err = parseNullTS(released); err != nil {
		return m, err
	}
	m.Notify, m.DrainOwned = notify == 1, owned == 1
	m.CancelledBy, m.ReleaseNote = cancelledBy.String, note.String
	return m, nil
}

func queryMaint(ctx context.Context, q queryer, where string, args ...any) ([]model.MaintenanceWindow, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+maintCols+` FROM fleet_maintenance WHERE `+where+` ORDER BY start_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.MaintenanceWindow
	for rows.Next() {
		m, err := scanMaint(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AddMaintenance books a window. In one transaction it refuses (wrapping
// model.ErrConflict) a window that overlaps another open, uncancelled window
// on the same host, and a booking past model.MaxOpenMaintenance open windows.
// The caller validates the fields.
func (s *Store) AddMaintenance(ctx context.Context, m model.MaintenanceWindow) error {
	return s.withTx(ctx, func(q queryer) error {
		open, err := queryMaint(ctx, q, `released_at IS NULL AND cancelled_at IS NULL`)
		if err != nil {
			return err
		}
		if len(open) >= model.MaxOpenMaintenance {
			return fmt.Errorf("%d open maintenance windows: %w", len(open), model.ErrConflict)
		}
		for _, o := range open {
			if model.MaintenanceOverlaps(m, o) {
				return fmt.Errorf("overlaps maintenance %s (%s to %s): %w", o.ID,
					o.Start.UTC().Format(time.RFC3339), o.End.UTC().Format(time.RFC3339), model.ErrConflict)
			}
		}
		notify := 0
		if m.Notify {
			notify = 1
		}
		_, err = q.ExecContext(ctx, `INSERT INTO fleet_maintenance (id, hid, start_at, end_at, reason, drain_lead_s, notify, created_by, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, m.ID, m.Hid, ts(m.Start), ts(m.End), m.Reason, m.DrainLeadS, notify, m.CreatedBy, ts(m.CreatedAt))
		return err
	})
}

// OpenMaintenance returns every window the controller has not released,
// cancelled ones included (a cancelled window that drained a host still has
// to give the host back).
func (s *Store) OpenMaintenance(ctx context.Context) ([]model.MaintenanceWindow, error) {
	return queryMaint(ctx, s.db, `released_at IS NULL`)
}

// MaintenanceWindows returns the open windows and those released at or after
// since, by start.
func (s *Store) MaintenanceWindows(ctx context.Context, since time.Time) ([]model.MaintenanceWindow, error) {
	return queryMaint(ctx, s.db, `released_at IS NULL OR released_at >= ?`, ts(since))
}

// Maintenance returns one window (model.ErrNotFound when unknown).
func (s *Store) Maintenance(ctx context.Context, id string) (model.MaintenanceWindow, error) {
	m, err := scanMaint(s.db.QueryRowContext(ctx, `SELECT `+maintCols+` FROM fleet_maintenance WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, fmt.Errorf("maintenance %q: %w", id, model.ErrNotFound)
	}
	return m, err
}

// CancelMaintenance marks an open, uncancelled window cancelled. A window that
// is unknown is model.ErrNotFound; one already cancelled or released is
// model.ErrBadState. The release of any drain it made is the tick's job.
func (s *Store) CancelMaintenance(ctx context.Context, id, by string, now time.Time) error {
	return s.withTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx, `UPDATE fleet_maintenance SET cancelled_at = ?, cancelled_by = ?
WHERE id = ? AND cancelled_at IS NULL AND released_at IS NULL`, ts(now), by, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}
		var one int
		if err := q.QueryRowContext(ctx, `SELECT 1 FROM fleet_maintenance WHERE id = ?`, id).Scan(&one); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("maintenance %q: %w", id, model.ErrNotFound)
		} else if err != nil {
			return err
		}
		return fmt.Errorf("maintenance %q is already cancelled or released: %w", id, model.ErrBadState)
	})
}

// MarkMaintenanceDrained records that the controller acted on the window's
// drain at at; owned says it moved an active host to draining. Only the first
// mark counts.
func (s *Store) MarkMaintenanceDrained(ctx context.Context, id string, at time.Time, owned bool) error {
	o := 0
	if owned {
		o = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE fleet_maintenance SET drained_at = ?, drain_owned = ?
WHERE id = ? AND drained_at IS NULL AND released_at IS NULL`, ts(at), o, id)
	return err
}

// ReleaseMaintenance closes a window with a note on what the controller did.
func (s *Store) ReleaseMaintenance(ctx context.Context, id string, at time.Time, note string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE fleet_maintenance SET released_at = ?, release_note = ?
WHERE id = ? AND released_at IS NULL`, ts(at), note, id)
	return err
}
