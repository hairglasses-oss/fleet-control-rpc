package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Fold actions reported by FoldRegistryAliases.
const (
	FoldFolded       = "folded"       // stale alias row and its dependent rows deleted
	FoldKept         = "kept"         // alias row left in place; Reason says what blocked the fold
	FoldUnregistered = "unregistered" // stored hid is neither a registry hid nor an alias
)

// FoldResult is one stored hid that is not a registry hid.
type FoldResult struct {
	Hid       string // the stored hid
	Canonical string // the registry hid it is an alias of; empty when unregistered or ambiguous
	Action    string // FoldFolded, FoldKept or FoldUnregistered
	Reason    string
}

// FoldRegistryAliases retires stored fleet_hosts rows left behind by a registry
// rename (workstation-beta became studio-host-6 with workstation-beta kept in
// aliases). A stored hid that is not a registry hid but matches, case
// insensitively, an alias or the registry_name of a registry entry is folded
// into that entry: the row and its dependent rows are deleted in one
// transaction, and only when the row has no evidence of life or history:
// heartbeat_at and verified_at NULL, and no lease, lease history, placement
// (any state), ledger or session rows. Anything else is kept and the result
// says why. A stored hid that is neither a registry hid nor an alias is left
// alone and reported as unregistered. A registry hid is never touched.
func (s *Store) FoldRegistryAliases(ctx context.Context, hosts []model.RegistryHost, now time.Time) ([]FoldResult, error) {
	_ = now // the fold is a pure delete; the clock is part of the store's method shape
	registry := make(map[string]bool, len(hosts))
	byName := map[string][]string{} // lower-cased alias or registry_name -> canonical hids
	for _, h := range hosts {
		registry[h.Hid] = true
	}
	for _, h := range hosts {
		seen := map[string]bool{}
		for _, n := range append([]string{h.RegistryName}, h.Aliases...) {
			k := strings.ToLower(strings.TrimSpace(n))
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			byName[k] = append(byName[k], h.Hid)
		}
	}

	rows, err := s.db.QueryContext(ctx, `SELECT hid FROM fleet_hosts ORDER BY hid`)
	if err != nil {
		return nil, err
	}
	var stored []string
	for rows.Next() {
		var hid string
		if err := rows.Scan(&hid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		stored = append(stored, hid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	var out []FoldResult
	var errs []string
	for _, hid := range stored {
		if registry[hid] {
			continue
		}
		cands := byName[strings.ToLower(hid)]
		if len(cands) == 0 {
			out = append(out, FoldResult{Hid: hid, Action: FoldUnregistered, Reason: "not a registry hid or alias"})
			continue
		}
		if len(cands) > 1 {
			sort.Strings(cands)
			out = append(out, FoldResult{Hid: hid, Action: FoldKept, Reason: "ambiguous alias of " + strings.Join(cands, ", ")})
			continue
		}
		res := FoldResult{Hid: hid, Canonical: cands[0]}
		err := s.withTx(ctx, func(q queryer) error {
			blockers, err := foldBlockers(ctx, q, hid)
			if err != nil {
				return err
			}
			if len(blockers) > 0 {
				res.Action, res.Reason = FoldKept, strings.Join(blockers, ", ")
				return nil
			}
			for _, stmt := range []string{
				`DELETE FROM fleet_host_labels WHERE hid=?`,
				`DELETE FROM fleet_host_seats WHERE hid=?`,
				`DELETE FROM fleet_host_facts WHERE hid=?`,
				`DELETE FROM fleet_lease_epochs WHERE hid=?`,
				`DELETE FROM fleet_sessions_meta WHERE hid=?`,
				`DELETE FROM iperf3_samples WHERE host=?`,
				`DELETE FROM fleet_hosts WHERE hid=?`,
			} {
				if _, err := q.ExecContext(ctx, stmt, hid); err != nil {
					return fmt.Errorf("%s: %w", strings.Fields(stmt)[2], err)
				}
			}
			res.Action, res.Reason = FoldFolded, "alias of registry hid "+cands[0]+"; no heartbeat, verification, lease or placement"
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", hid, err))
			continue
		}
		out = append(out, res)
	}
	if len(errs) > 0 {
		return out, fmt.Errorf("store: FoldRegistryAliases: %s", strings.Join(errs, "; "))
	}
	return out, nil
}

// foldBlockers lists the evidence that keeps a stored alias row.
func foldBlockers(ctx context.Context, q queryer, hid string) ([]string, error) {
	var hb, ver sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT heartbeat_at, verified_at FROM fleet_hosts WHERE hid=?`, hid).Scan(&hb, &ver); err != nil {
		return nil, err
	}
	var out []string
	if hb.Valid {
		out = append(out, "heartbeat")
	}
	if ver.Valid {
		out = append(out, "verified")
	}
	for _, c := range []struct{ name, query string }{
		{"lease", `SELECT COUNT(*) FROM fleet_host_leases WHERE hid=?`},
		{"placements", `SELECT COUNT(*) FROM fleet_placements WHERE hid=?`},
		{"lease-history", `SELECT COUNT(*) FROM fleet_lease_history WHERE hid=?`},
		{"ledger", `SELECT COUNT(*) FROM fleet_ledger WHERE hid=?`},
		{"sessions", `SELECT COUNT(*) FROM fleet_sessions WHERE hid=?`},
	} {
		var n int
		if err := q.QueryRowContext(ctx, c.query, hid).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			out = append(out, c.name)
		}
	}
	return out, nil
}
