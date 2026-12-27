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

// Storage of the per-host codexwall.* probe facts (internal/probe/codexwall.go).
// Same shape as gitsync.go: the controller keeps the
// REMOTE TEXT as the agent sent it, filtered to the fixed key vocabulary and a
// size bound, and the api layer parses and validates it on every read. A report
// without codexwall.state clears the row, so an agent that stops sampling reads
// absent, not an old reading.
//
// The table is created by ApplyCodexWall itself (CREATE TABLE IF NOT EXISTS) and
// a read of a database with no such table answers "never reported".
//
// Wiring: the api layer calls ApplyCodexWall right after ApplyHostReport
// (internal/controller/api/api.go handlePutHost, through the optional
// CodexWallApplier interface), in its own transaction.

const (
	codexWallFactMaxLen = 2048

	codexWallDDL = `CREATE TABLE IF NOT EXISTS fleet_host_codexwall (
  hid         TEXT PRIMARY KEY REFERENCES fleet_hosts(hid),
  facts_json  TEXT NOT NULL,
  received_at TEXT NOT NULL
)`
)

// codexWallKeyRE is the whole fact vocabulary: the header facts and
// codexwall.t.0 to codexwall.t.39.
var codexWallKeyRE = regexp.MustCompile(`^codexwall\.(state|reason|observed_at|window_h|homes|scanned|unreadable|unreadable_reasons|skipped_imported|files_capped|agent_build|counts|truncated|t\.([0-9]|[123][0-9]))$`)

// codexWallOf keeps the known codexwall.* facts of one report; nil when the
// report has no codexwall.state.
func codexWallOf(facts map[string]string) map[string]string {
	if _, ok := facts["codexwall.state"]; !ok {
		return nil
	}
	out := map[string]string{}
	for k, v := range facts {
		if codexWallKeyRE.MatchString(k) && len(v) <= codexWallFactMaxLen && !strings.ContainsRune(v, 0) {
			out[k] = v
		}
	}
	return out
}

// CodexWallInReport marks that ApplyHostReport already stores the codexwall.*
// facts in the report's own transaction (like gitsync), so the API handler must
// not apply them a second time (api.codexWallInReport).
func (s *Store) CodexWallInReport() {}

// ApplyCodexWall replaces the stored group with this report's (or clears it).
// ApplyHostReport does the same inside its transaction; this stays for callers
// that hold only the facts.
func (s *Store) ApplyCodexWall(ctx context.Context, hid string, facts map[string]string, now time.Time) error {
	return s.withTx(ctx, func(q queryer) error { return applyCodexWall(ctx, q, hid, facts, now) })
}

func applyCodexWall(ctx context.Context, q queryer, hid string, facts map[string]string, now time.Time) error {
	if _, err := q.ExecContext(ctx, codexWallDDL); err != nil {
		return err
	}
	g := codexWallOf(facts)
	if g == nil {
		_, err := q.ExecContext(ctx, `DELETE FROM fleet_host_codexwall WHERE hid=?`, hid)
		return err
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO fleet_host_codexwall (hid, facts_json, received_at) VALUES (?,?,?)
ON CONFLICT(hid) DO UPDATE SET facts_json=excluded.facts_json, received_at=excluded.received_at`, hid, string(b), ts(now))
	return err
}

// CodexWallFacts returns the stored codexwall.* facts of one host and when the
// controller received them; found is false when the host never reported them
// (or its latest report carried none).
func (s *Store) CodexWallFacts(ctx context.Context, hid string) (facts map[string]string, receivedAt time.Time, found bool, err error) {
	var raw, at string
	err = s.db.QueryRowContext(ctx, `SELECT facts_json, received_at FROM fleet_host_codexwall WHERE hid=?`, hid).Scan(&raw, &at)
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
