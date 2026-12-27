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

// Storage of the per-host tool.* probe facts (internal/probe/toolcaps.go).
// Like gitsync, the controller keeps the remote text filtered to the fixed key
// vocabulary and a size bound; the api layer validates it on every read
// (internal/controller/api/toolcaps.go). A report with no tool.<name>.present
// key clears the row, so an agent that stops reporting reads absent.
//
// The table is created by applyToolCaps itself in the report's transaction and
// a read of a database without it answers "never reported" (no migration seam).
//
// Wiring: hosts.go ApplyHostReport calls applyToolCaps next to applyGitSync
// (TestToolCapsThroughApplyHostReport).

const (
	toolCapsFactMaxLen = 64

	toolCapsDDL = `CREATE TABLE IF NOT EXISTS fleet_host_toolcaps (
  hid         TEXT PRIMARY KEY REFERENCES fleet_hosts(hid),
  facts_json  TEXT NOT NULL,
  received_at TEXT NOT NULL
)`
)

// toolCapsKeyRE is the whole vocabulary: tool.<claude|codex|agy|cline>.<present|
// version|headless|checked_at>, plus the agy canary keys, the codex canary keys and the op-sa
// route (secret.op_sa.<ready|reason>), which rides in the same group.
var toolCapsKeyRE = regexp.MustCompile(`^(tool\.((claude|codex|agy|cline)\.(present|version|headless|checked_at)|agy\.(canary|canary_at|canary_reason|models|default_model)|codex\.(canary|canary_at|canary_reason|canary_resets_at))|secret\.op_sa\.(ready|reason))$`)

// toolCapsOf keeps the known tool.* facts of one report; nil when the report
// carries no tool.<name>.present.
func toolCapsOf(facts map[string]string) map[string]string {
	var out map[string]string
	for k, v := range facts {
		if !toolCapsKeyRE.MatchString(k) || len(v) > toolCapsFactMaxLen || strings.ContainsRune(v, 0) {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[k] = v
	}
	for k := range out {
		if strings.HasSuffix(k, ".present") {
			return out
		}
	}
	return nil
}

// applyToolCaps replaces the stored group with this report's (or clears it).
func applyToolCaps(ctx context.Context, q queryer, hid string, facts map[string]string, now time.Time) error {
	if _, err := q.ExecContext(ctx, toolCapsDDL); err != nil {
		return err
	}
	g := toolCapsOf(facts)
	if g == nil {
		_, err := q.ExecContext(ctx, `DELETE FROM fleet_host_toolcaps WHERE hid=?`, hid)
		return err
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO fleet_host_toolcaps (hid, facts_json, received_at) VALUES (?,?,?)
ON CONFLICT(hid) DO UPDATE SET facts_json=excluded.facts_json, received_at=excluded.received_at`, hid, string(b), ts(now))
	return err
}

// ToolCapsFacts returns the stored tool.* facts of one host and when the
// controller received them; found is false when the host never reported them
// (or its latest report carried none).
func (s *Store) ToolCapsFacts(ctx context.Context, hid string) (facts map[string]string, receivedAt time.Time, found bool, err error) {
	var raw, at string
	err = s.db.QueryRowContext(ctx, `SELECT facts_json, received_at FROM fleet_host_toolcaps WHERE hid=?`, hid).Scan(&raw, &at)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if json.Unmarshal([]byte(raw), &facts) != nil {
		return nil, time.Time{}, false, nil
	}
	t, perr := parseTS(at)
	if perr != nil {
		return nil, time.Time{}, false, nil
	}
	return facts, t, true, nil
}
