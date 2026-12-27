package store

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Per-session memory samples. The probe publishes sessmem.* facts
// every cycle (internal/probe/sessmem.go); the controller keeps at most one
// sample per host per sessMemEvery, so a week of six hosts stays near 12k rows,
// and drops samples older than sessMemRetention for that host on each report.
// Values are validated on write: an out-of-vocabulary tool, a non-numeric or
// out-of-range size, a list longer than n or than the probe's cap, or a basis
// other than pss|rss drops that tool's sample (never the report).
//
// The table is created by applySessMem in the report's transaction; a read of
// a database without it answers no samples.
// Wiring: hosts.go ApplyHostReport (TestSessMemThroughApplyHostReport).

const (
	sessMemEvery     = 5 * time.Minute
	sessMemRetention = 14 * 24 * time.Hour
	sessMemMaxList   = 64      // probe.SessMemMaxList
	sessMemMaxMiB    = 1 << 20 // 1 TiB per session is not a reading

	sessMemDDL = `CREATE TABLE IF NOT EXISTS fleet_host_sessmem (
  hid      TEXT NOT NULL REFERENCES fleet_hosts(hid),
  at       TEXT NOT NULL,
  tool     TEXT NOT NULL,
  n        INTEGER NOT NULL,
  mib_json TEXT NOT NULL,
  basis    TEXT NOT NULL
)`
	sessMemIdx = `CREATE INDEX IF NOT EXISTS fleet_host_sessmem_hid_at ON fleet_host_sessmem(hid, at)`
)

var sessMemTools = []string{"claude", "codex", "agy", "cline"}

// sessMemOf parses one report's sessmem facts; nil when the reading is not
// observed or has no valid tool row.
func sessMemOf(facts map[string]string) (basis string, rows map[string]model.SessMemSample) {
	if facts["sessmem.state"] != "observed" {
		return "", nil
	}
	basis = facts["sessmem.basis"]
	if basis != "pss" && basis != "rss" {
		return "", nil
	}
	rows = map[string]model.SessMemSample{}
	for _, t := range sessMemTools {
		ns, ok := facts["sessmem."+t+".n"]
		if !ok {
			continue
		}
		n, err := strconv.Atoi(ns)
		if err != nil || n <= 0 || n > 10000 {
			continue
		}
		parts := strings.Split(facts["sessmem."+t+".mib"], ",")
		if len(parts) > n || len(parts) > sessMemMaxList {
			continue
		}
		mib := make([]int, 0, len(parts))
		good := true
		for _, p := range parts {
			v, err := strconv.Atoi(p)
			if err != nil || v < 0 || v > sessMemMaxMiB {
				good = false
				break
			}
			mib = append(mib, v)
		}
		if good {
			rows[t] = model.SessMemSample{Tool: t, N: n, MiB: mib, Basis: basis}
		}
	}
	return basis, rows
}

func applySessMem(ctx context.Context, q queryer, hid string, facts map[string]string, now time.Time) error {
	if _, err := q.ExecContext(ctx, sessMemDDL); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, sessMemIdx); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM fleet_host_sessmem WHERE hid=? AND at < ?`, hid, ts(now.Add(-sessMemRetention))); err != nil {
		return err
	}
	basis, rows := sessMemOf(facts)
	if basis == "" {
		return nil
	}
	var last string
	_ = q.QueryRowContext(ctx, `SELECT COALESCE(MAX(at),'') FROM fleet_host_sessmem WHERE hid=?`, hid).Scan(&last)
	if last != "" {
		if t, err := parseTS(last); err == nil && !t.After(now) && now.Sub(t) < sessMemEvery {
			return nil
		}
	}
	// A host with no sessions still records that it looked: one row, tool "".
	if len(rows) == 0 {
		_, err := q.ExecContext(ctx, `INSERT INTO fleet_host_sessmem (hid, at, tool, n, mib_json, basis) VALUES (?,?,?,?,?,?)`,
			hid, ts(now), "", 0, "[]", basis)
		return err
	}
	for _, t := range sessMemTools {
		r, ok := rows[t]
		if !ok {
			continue
		}
		b, err := json.Marshal(r.MiB)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO fleet_host_sessmem (hid, at, tool, n, mib_json, basis) VALUES (?,?,?,?,?,?)`,
			hid, ts(now), t, r.N, string(b), basis); err != nil {
			return err
		}
	}
	return nil
}

// SessMemSamples returns every stored sample at or after since, oldest first.
// Rows with tool "" record a reading that found no session.
func (s *Store) SessMemSamples(ctx context.Context, since time.Time) ([]model.SessMemSample, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT hid, at, tool, n, mib_json, basis FROM fleet_host_sessmem WHERE at >= ? ORDER BY at, hid, tool`, ts(since))
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []model.SessMemSample
	for rows.Next() {
		var r model.SessMemSample
		var at, raw string
		if err := rows.Scan(&r.Hid, &at, &r.Tool, &r.N, &raw, &r.Basis); err != nil {
			return nil, err
		}
		t, err := parseTS(at)
		if err != nil || json.Unmarshal([]byte(raw), &r.MiB) != nil {
			continue
		}
		r.At = t
		out = append(out, r)
	}
	return out, rows.Err()
}
