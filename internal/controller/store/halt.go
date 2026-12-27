package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// migrateHalt creates the single-row fleet HALT table. It is
// idempotent: CREATE TABLE IF NOT EXISTS on every open.
func migrateHalt(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fleet_halt (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	reason     TEXT NOT NULL,
	raised_by  TEXT NOT NULL,
	raised_at  TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	cleared_at TEXT,
	cleared_by TEXT
)`)
	return err
}

// HaltState returns the HALT record, raised, expired or cleared alike, or nil
// when no HALT was ever raised. Whether it is in force is the caller's call
// (model.HaltRecord.Active), so an expired HALT needs no timer.
func (s *Store) HaltState(ctx context.Context) (*model.HaltRecord, error) {
	var rec model.HaltRecord
	var raised, expires string
	var cleared, clearedBy sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT reason, raised_by, raised_at, expires_at, cleared_at, cleared_by FROM fleet_halt WHERE id = 1`).
		Scan(&rec.Reason, &rec.RaisedBy, &raised, &expires, &cleared, &clearedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if rec.RaisedAt, err = parseTS(raised); err != nil {
		return nil, err
	}
	if rec.ExpiresAt, err = parseTS(expires); err != nil {
		return nil, err
	}
	if rec.ClearedAt, err = parseNullTS(cleared); err != nil {
		return nil, err
	}
	rec.ClearedBy = clearedBy.String
	return &rec, nil
}

// RaiseHalt records a HALT, replacing any earlier record.
func (s *Store) RaiseHalt(ctx context.Context, rec model.HaltRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO fleet_halt (id, reason, raised_by, raised_at, expires_at, cleared_at, cleared_by)
VALUES (1, ?, ?, ?, ?, NULL, NULL)
ON CONFLICT(id) DO UPDATE SET reason=excluded.reason, raised_by=excluded.raised_by, raised_at=excluded.raised_at,
	expires_at=excluded.expires_at, cleared_at=NULL, cleared_by=NULL`,
		rec.Reason, rec.RaisedBy, ts(rec.RaisedAt), ts(rec.ExpiresAt))
	return err
}

// ClearHalt marks the HALT cleared by `by` at `at`. It reports whether a HALT
// was in force (raised, not cleared, not expired) when it was cleared.
func (s *Store) ClearHalt(ctx context.Context, by string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE fleet_halt SET cleared_at = ?, cleared_by = ?
WHERE id = 1 AND cleared_at IS NULL AND expires_at > ?`, ts(at), by, ts(at))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
