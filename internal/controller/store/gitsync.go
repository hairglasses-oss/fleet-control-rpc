package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Storage of the per-host gitsync.* probe facts (internal/probe/gitsync.go).
// The controller keeps the REMOTE TEXT as the agent
// sent it, filtered to the fixed key vocabulary and a size bound, and the
// api layer parses and validates it on every read (internal/controller/api/
// gitsync.go). A report without gitsync.state clears the row, so an agent that
// stops sampling reads absent, not an old reading.
//
// The table is created by applyGitSync itself (CREATE TABLE IF NOT EXISTS in the
// report's transaction) and a read of a database that has no such table answers
// "never reported", so there is no migration seam and a reader never fails
// because the writer has not run yet.
//
// Wiring: hosts.go ApplyHostReport calls applyGitSync after applyHostFacts, in
// the same transaction (TestGitSyncThroughApplyHostReport).

const (
	gitSyncFactMaxLen = 2048

	gitSyncDDL = `CREATE TABLE IF NOT EXISTS fleet_host_gitsync (
  hid         TEXT PRIMARY KEY REFERENCES fleet_hosts(hid),
  facts_json  TEXT NOT NULL,
  received_at TEXT NOT NULL
)`
)

// gitSyncKeyRE is the whole fact vocabulary: gitsync.state, .reason,
// .observed_at, .agent_build, .count, .dropped and .checkout.0 to .checkout.9.
var gitSyncKeyRE = regexp.MustCompile(`^gitsync\.(state|reason|observed_at|agent_build|count|dropped|checkout\.[0-9])$`)

// gitSyncOf keeps the known gitsync.* facts of one report; nil when the report
// has no gitsync.state.
func gitSyncOf(facts map[string]string) map[string]string {
	if _, ok := facts["gitsync.state"]; !ok {
		return nil
	}
	out := map[string]string{}
	for k, v := range facts {
		if gitSyncKeyRE.MatchString(k) && len(v) <= gitSyncFactMaxLen && !strings.ContainsRune(v, 0) {
			out[k] = v
		}
	}
	return out
}

// applyGitSync replaces the stored group with this report's (or clears it).
func applyGitSync(ctx context.Context, q queryer, hid string, facts map[string]string, now time.Time) error {
	if _, err := q.ExecContext(ctx, gitSyncDDL); err != nil {
		return err
	}
	g := gitSyncOf(facts)
	if g == nil {
		_, err := q.ExecContext(ctx, `DELETE FROM fleet_host_gitsync WHERE hid=?`, hid)
		return err
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO fleet_host_gitsync (hid, facts_json, received_at) VALUES (?,?,?)
ON CONFLICT(hid) DO UPDATE SET facts_json=excluded.facts_json, received_at=excluded.received_at`, hid, string(b), ts(now))
	return err
}

// GitSyncFacts returns the stored gitsync.* facts of one host and when the
// controller received them; found is false when the host never reported them
// (or its latest report carried none).
func (s *Store) GitSyncFacts(ctx context.Context, hid string) (facts map[string]string, receivedAt time.Time, found bool, err error) {
	var raw, at string
	err = s.db.QueryRowContext(ctx, `SELECT facts_json, received_at FROM fleet_host_gitsync WHERE hid=?`, hid).Scan(&raw, &at)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return nil, time.Time{}, false, nil // nothing was ever stored
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if json.Unmarshal([]byte(raw), &facts) != nil {
		return nil, time.Time{}, false, nil // an undecodable row reads as never reported
	}
	t, perr := parseTS(at)
	if perr != nil {
		return nil, time.Time{}, false, nil
	}
	return facts, t, true, nil
}
