package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var _ model.UptimeStore = (*Store)(nil)

// UptimeKeep is how long heartbeat minutes are kept; the longest window read
// is 7 days, so 30 leaves room for a later one without a migration.
const UptimeKeep = 30 * 24 * time.Hour

// migrateUptime creates the per-host heartbeat minute set. One
// row is one wall-clock minute (unix seconds / 60) in which the controller
// accepted at least one heartbeat from the host.
func migrateUptime(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fleet_host_uptime (
  hid    TEXT NOT NULL,
  minute INTEGER NOT NULL,
  PRIMARY KEY (hid, minute)
) WITHOUT ROWID`)
	return err
}

// RecordUptime marks now's minute as heard from hid and drops that host's
// minutes older than UptimeKeep. Idempotent within a minute.
func (s *Store) RecordUptime(ctx context.Context, hid string, now time.Time) error {
	m := now.Unix() / 60
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO fleet_host_uptime (hid, minute) VALUES (?,?)`, hid, m); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM fleet_host_uptime WHERE hid=? AND minute<?`, hid, m-int64(UptimeKeep/time.Minute))
	return err
}

// Uptimes returns, per host with any recorded minute, the share of completed
// minutes in the window (the current minute is excluded: its heartbeat may
// not have arrived yet) that carry a heartbeat. The window starts no earlier
// than the host's first recorded minute, so time before recording began (a
// new host, or a controller that predates this table) is not counted as down.
// A host whose clipped window has no completed minute is omitted.
func (s *Store) Uptimes(ctx context.Context, window time.Duration, now time.Time) (map[string]model.Uptime, error) {
	end := now.Unix()/60 - 1 // last completed minute
	start := end - int64(window/time.Minute) + 1
	rows, err := s.db.QueryContext(ctx, `SELECT hid, MIN(minute),
 SUM(CASE WHEN minute>=? AND minute<=? THEN 1 ELSE 0 END)
 FROM fleet_host_uptime GROUP BY hid`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]model.Uptime{}
	for rows.Next() {
		var hid string
		var first, heard int64
		if err := rows.Scan(&hid, &first, &heard); err != nil {
			return nil, err
		}
		from := start
		if first > from {
			from = first
		}
		expected := end - from + 1
		if expected <= 0 {
			continue
		}
		if heard > expected { // cannot happen; keep the ratio a ratio
			heard = expected
		}
		out[hid] = model.Uptime{
			WindowS: int64(window / time.Second), CoveredS: expected * 60,
			HeardMinutes: heard, ExpectedMinutes: expected,
			Ratio: float64(heard) / float64(expected),
		}
	}
	return out, rows.Err()
}
