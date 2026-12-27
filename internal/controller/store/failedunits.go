package store

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Failed-unit episodes. The probe publishes units.failed.<scope>.* facts
// (internal/probe/failedunits.go); every report is folded here into one row per
// episode: a unit of a host and scope that entered the failed state (first_seen),
// was last observed failed (last_seen), and left it (recovered_at, NULL while
// open). MTTR is recovered_at - first_seen over closed episodes.
//
// Inference rules, each one conservative:
//   - A scope whose state is not "ok", or a report with no units.failed facts at
//     all, changes nothing: silence never closes an episode.
//   - An open episode closes only when an ok report for its scope lists every
//     failed unit (count equals the published rows) and this unit is not among
//     them. A truncated list closes nothing.
//   - first_seen is systemd's StateChangeTimestamp when the probe published one
//     not after the observation, else the observation time (first_seen_source
//     says which). A unit already open keeps its first_seen.
//   - recovered_at is the observation time (units.failed.checked_at when it is a
//     valid time between last_seen and the controller's clock, else now), so a
//     long agent outage does not stretch an MTTR past the first report back.
//
// "Recovered" means systemd stopped listing the unit as failed: a restart that
// succeeded, `systemctl reset-failed`, or a transient unit garbage-collected.
// Closed episodes older than failedUnitsRetention are pruned per host on apply.
//
// The table is created by applyFailedUnits in the report's transaction; a read
// of a database without it answers no episodes.
// Wiring: hosts.go ApplyHostReport (TestFailedUnitsThroughApplyHostReport).

const (
	failedUnitsRetention = 90 * 24 * time.Hour
	failedUnitsCap       = 32 // matches probe.FailedUnitsCap; rows past it are ignored

	failedUnitsDDL = `CREATE TABLE IF NOT EXISTS fleet_host_failed_units (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  hid               TEXT NOT NULL REFERENCES fleet_hosts(hid),
  scope             TEXT NOT NULL,
  unit              TEXT NOT NULL,
  first_seen        TEXT NOT NULL,
  first_seen_source TEXT NOT NULL,
  last_seen         TEXT NOT NULL,
  recovered_at      TEXT
)`
	failedUnitsIdx = `CREATE INDEX IF NOT EXISTS fleet_host_failed_units_open ON fleet_host_failed_units(hid, scope, unit) WHERE recovered_at IS NULL`
)

var (
	failedUnitScopes = []string{"user", "system"}
	failedUnitNameRE = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]{1,240}\.(service|socket|target|device|mount|automount|swap|timer|path|slice|scope)$`)
)

type failedScopeReport struct {
	complete bool
	units    map[string]*time.Time // unit -> systemd since (nil when "-")
}

// failedUnitsOf parses one report's units.failed facts; scopes not ok are absent.
func failedUnitsOf(facts map[string]string) map[string]failedScopeReport {
	out := map[string]failedScopeReport{}
	for _, scope := range failedUnitScopes {
		pre := "units.failed." + scope + "."
		if facts[pre+"state"] != "ok" {
			continue
		}
		count, err := strconv.Atoi(facts[pre+"count"])
		if err != nil || count < 0 {
			continue
		}
		rep := failedScopeReport{units: map[string]*time.Time{}}
		valid := true
		rows := 0
		for i := 0; i < failedUnitsCap; i++ {
			v, ok := facts[pre+twoDigits(i)]
			if !ok {
				break
			}
			rows++
			name, since, ok := strings.Cut(v, " ")
			if !ok || !failedUnitNameRE.MatchString(name) {
				valid = false
				continue
			}
			var t *time.Time
			if since != "-" {
				p, err := time.Parse(time.RFC3339, since)
				if err != nil {
					valid = false
					continue
				}
				p = p.UTC()
				t = &p
			}
			rep.units[name] = t
		}
		rep.complete = valid && rows == count && len(rep.units) == count
		out[scope] = rep
	}
	return out
}

func twoDigits(i int) string {
	if i < 10 {
		return "0" + strconv.Itoa(i)
	}
	return strconv.Itoa(i)
}

// applyFailedUnits folds one report into the episode table.
func applyFailedUnits(ctx context.Context, q queryer, hid string, facts map[string]string, now time.Time) error {
	if _, err := q.ExecContext(ctx, failedUnitsDDL); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, failedUnitsIdx); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM fleet_host_failed_units WHERE hid=? AND recovered_at IS NOT NULL AND recovered_at < ?`,
		hid, ts(now.Add(-failedUnitsRetention))); err != nil {
		return err
	}
	reps := failedUnitsOf(facts)
	if len(reps) == 0 {
		return nil
	}
	obs := now
	if t, err := time.Parse(time.RFC3339, facts["units.failed.checked_at"]); err == nil && !t.After(now) && now.Sub(t) < 24*time.Hour {
		obs = t.UTC()
	}
	for _, scope := range failedUnitScopes {
		rep, ok := reps[scope]
		if !ok {
			continue
		}
		open := map[string]int64{}
		lastSeen := map[int64]time.Time{}
		rows, err := q.QueryContext(ctx, `SELECT id, unit, last_seen FROM fleet_host_failed_units WHERE hid=? AND scope=? AND recovered_at IS NULL`, hid, scope)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var unit, ls string
			if err := rows.Scan(&id, &unit, &ls); err != nil {
				rows.Close()
				return err
			}
			open[unit] = id
			if t, err := parseTS(ls); err == nil {
				lastSeen[id] = t
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for unit, since := range rep.units {
			if id, ok := open[unit]; ok {
				if _, err := q.ExecContext(ctx, `UPDATE fleet_host_failed_units SET last_seen=? WHERE id=?`, ts(obs), id); err != nil {
					return err
				}
				continue
			}
			first, source := obs, "controller"
			if since != nil && !since.After(obs) {
				first, source = *since, "systemd"
			}
			if _, err := q.ExecContext(ctx, `INSERT INTO fleet_host_failed_units (hid, scope, unit, first_seen, first_seen_source, last_seen) VALUES (?,?,?,?,?,?)`,
				hid, scope, unit, ts(first), source, ts(obs)); err != nil {
				return err
			}
		}
		if !rep.complete {
			continue
		}
		for unit, id := range open {
			if _, still := rep.units[unit]; still {
				continue
			}
			at := obs
			if ls, ok := lastSeen[id]; ok && at.Before(ls) {
				at = ls
			}
			if _, err := q.ExecContext(ctx, `UPDATE fleet_host_failed_units SET recovered_at=? WHERE id=?`, ts(at), id); err != nil {
				return err
			}
		}
	}
	return nil
}

// FailedUnitEpisodes returns every open episode and every episode recovered at
// or after since, ordered by host, scope, unit and first_seen.
func (s *Store) FailedUnitEpisodes(ctx context.Context, since time.Time) ([]model.FailedUnitEpisode, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT hid, scope, unit, first_seen, first_seen_source, last_seen, recovered_at
FROM fleet_host_failed_units WHERE recovered_at IS NULL OR recovered_at >= ?
ORDER BY hid, scope, unit, first_seen`, ts(since))
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []model.FailedUnitEpisode
	for rows.Next() {
		var e model.FailedUnitEpisode
		var first, last string
		var rec *string
		if err := rows.Scan(&e.Hid, &e.Scope, &e.Unit, &first, &e.FirstSeenSource, &last, &rec); err != nil {
			return nil, err
		}
		f, err1 := parseTS(first)
		l, err2 := parseTS(last)
		if err1 != nil || err2 != nil {
			continue
		}
		e.FirstSeen, e.LastSeen = f, l
		if rec != nil {
			r, err := parseTS(*rec)
			if err != nil {
				continue
			}
			e.RecoveredAt = &r
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
