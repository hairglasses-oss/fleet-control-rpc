package store

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var _ model.Iperf3FloorReader = (*Store)(nil)

// Retention of the per-path sample history: the newest iperf3KeepPerPath rows
// per (host, peer), and nothing older than iperf3KeepFor on any path.
const (
	iperf3KeepPerPath = 24
	iperf3KeepFor     = 7 * 24 * time.Hour
)

// migrateIperf3Samples creates the rolling sample history and, on
// a store that predates it, seeds it from the current and previous sample
// already on fleet_hosts so the floor does not start from zero. Idempotent:
// the primary key makes the seed a no-op once a row exists.
func migrateIperf3Samples(ctx context.Context, db *sql.DB) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS iperf3_samples (
  host TEXT NOT NULL,
  peer TEXT NOT NULL,
  mbps REAL NOT NULL,
  at   TEXT NOT NULL,
  PRIMARY KEY (host, peer, at)
)`,
		`INSERT OR IGNORE INTO iperf3_samples (host, peer, mbps, at)
 SELECT hid, iperf3_peer, iperf3_mbps, iperf3_at FROM fleet_hosts
 WHERE iperf3_peer<>'' AND iperf3_mbps IS NOT NULL AND iperf3_at IS NOT NULL`,
		`INSERT OR IGNORE INTO iperf3_samples (host, peer, mbps, at)
 SELECT hid, iperf3_peer, iperf3_prev_mbps, iperf3_prev_at FROM fleet_hosts
 WHERE iperf3_peer<>'' AND iperf3_prev_mbps IS NOT NULL AND iperf3_prev_at IS NOT NULL`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// recordIperf3Sample stores one NEW sample for the path host -> peer and
// prunes: the newest iperf3KeepPerPath rows on that path, and any row of the
// host older than iperf3KeepFor before now. An empty peer is no path.
func recordIperf3Sample(ctx context.Context, q queryer, hid, peer string, mbps float64, at, now time.Time) error {
	if peer == "" {
		return nil
	}
	if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO iperf3_samples (host, peer, mbps, at) VALUES (?,?,?,?)`,
		hid, peer, mbps, ts(at)); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM iperf3_samples WHERE host=? AND peer=? AND at NOT IN (
 SELECT at FROM iperf3_samples WHERE host=? AND peer=? ORDER BY at DESC LIMIT ?)`,
		hid, peer, hid, peer, iperf3KeepPerPath); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `DELETE FROM iperf3_samples WHERE host=? AND at < ?`, hid, ts(now.Add(-iperf3KeepFor)))
	return err
}

// Iperf3Floor reports the lowest mbps and the sample count on the path
// host -> peer over the accounting.Iperf3FloorWindow ending at now. Only rows
// on exactly this peer count, so a peer change starts a fresh floor. Zero
// samples gives (0, 0, nil).
func (s *Store) Iperf3Floor(ctx context.Context, hid, peer string, now time.Time) (model.Iperf3FloorStat, error) {
	if peer == "" {
		return model.Iperf3FloorStat{}, nil
	}
	var min sql.NullFloat64
	var oldest sql.NullString
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT MIN(mbps), COUNT(*), MIN(at) FROM iperf3_samples
 WHERE host=? AND peer=? AND at >= ? AND at <= ?`,
		hid, peer, ts(now.Add(-accounting.Iperf3FloorWindow)), ts(now)).Scan(&min, &n, &oldest)
	if err != nil || !min.Valid || !oldest.Valid {
		return model.Iperf3FloorStat{}, err
	}
	at, err := parseTS(oldest.String)
	if err != nil {
		return model.Iperf3FloorStat{}, err
	}
	return model.Iperf3FloorStat{Mbps: min.Float64, Samples: n, Oldest: at}, nil
}

// migrateHosts adds the persisted iperf3 sample columns and the
// quiet-drain flag state_notify (1 = tell sessions, 0 = quiet) and
// the deploy_* columns (deploy.go) to a fleet_hosts table created before them. Fresh stores get them here too.
func migrateHosts(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(fleet_hosts)`)
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	err = collect(rows, func() error {
		var id, nn, pk int
		var name, typ string
		var def any
		if err := rows.Scan(&id, &name, &typ, &nn, &def, &pk); err != nil {
			return err
		}
		cols[name] = true
		return nil
	})
	if err != nil {
		return err
	}
	want := [][2]string{
		{"iperf3_mbps", "REAL"},
		{"iperf3_at", "TEXT"},
		{"iperf3_peer", "TEXT"},
		{"iperf3_prev_mbps", "REAL"},
		{"iperf3_prev_at", "TEXT"},
		{"state_notify", "INTEGER NOT NULL DEFAULT 1"},
		{"net_relay_since", "TEXT"},
		{"net_direct_streak", "INTEGER NOT NULL DEFAULT 0"},
	} // hosts_relay.go, 2026-11-11
	for _, c := range append(append(want, deployColumns...), pressureColumns...) {
		if !cols[c[0]] {
			if _, err := db.ExecContext(ctx, `ALTER TABLE fleet_hosts ADD COLUMN `+c[0]+` `+c[1]); err != nil {
				return err
			}
		}
	}
	return migrateIperf3Samples(ctx, db)
}

// iperf3Peer is the peer the sample was taken against, as the probe published
// it (internal/probe/iperf3.go validates it); anything over 253 bytes is
// dropped rather than stored.
func iperf3Peer(facts map[string]string) string {
	if p := facts["net.iperf3_peer"]; len(p) <= 253 {
		return p
	}
	return ""
}

// iperf3Sample reads one observed bandwidth sample from the probe facts
// (internal/probe/iperf3.go): state observed, a finite positive
// net.iperf3_mbps and an RFC 3339 net.iperf3_at no later than a minute past
// now. Anything else is no sample.
func iperf3Sample(facts map[string]string, now time.Time) (float64, time.Time, bool) {
	if facts["net.iperf3_state"] != "observed" {
		return 0, time.Time{}, false
	}
	mbps, err := strconv.ParseFloat(facts["net.iperf3_mbps"], 64)
	if err != nil || math.IsNaN(mbps) || math.IsInf(mbps, 0) || mbps <= 0 {
		return 0, time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, facts["net.iperf3_at"])
	if err != nil || at.After(now.Add(time.Minute)) {
		return 0, time.Time{}, false
	}
	return mbps, at.UTC(), true
}
