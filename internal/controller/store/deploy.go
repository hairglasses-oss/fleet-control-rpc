package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Deploy-checkout freshness: the probe's deploy.* facts
// (internal/probe/deploy.go) are stored as the host's newest reading. Every
// column holds a validated enum, a hex sha or an RFC 3339 time, never host
// text. The columns are added by migrateHosts.
var deployColumns = [][2]string{
	{"deploy_state", "TEXT"},
	{"deploy_sha", "TEXT"},
	{"deploy_committed_at", "TEXT"},
	{"deploy_timer", "TEXT"},
	{"deploy_last_trigger", "TEXT"},
	{"deploy_observed_at", "TEXT"},
}

func validDeployState(s string) bool { return s == "observed" || s == "absent" || s == "error" }

func isHexSha(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validDeployTimer(s string) string {
	switch s {
	case "active", "inactive", "absent", "unknown":
		return s
	}
	return "unknown"
}

// applyDeployFacts stores the host's deploy reading from the report facts. A
// report without deploy.scripts_state (an agent that predates the collector, or
// one with it off) leaves the stored reading alone, so it ages out to unknown
// at the API. A reading older than the stored one is ignored. observed_at is the
// report's own time, clamped to the controller's clock plus a minute.
func applyDeployFacts(ctx context.Context, q queryer, hid string, facts map[string]string, reportAt, now time.Time) error {
	state := facts["deploy.scripts_state"]
	if !validDeployState(state) {
		return nil
	}
	sha := facts["deploy.scripts_sha"]
	var committed, trigger any
	if t, err := time.Parse(time.RFC3339, facts["deploy.scripts_committed_at"]); err == nil && !t.After(now.Add(time.Minute)) {
		committed = ts(t.UTC())
	}
	if t, err := time.Parse(time.RFC3339, facts["deploy.timer_last_trigger"]); err == nil && !t.After(now.Add(time.Minute)) {
		trigger = ts(t.UTC())
	}
	if state == "observed" && !isHexSha(sha) {
		state, sha, committed = "error", "", nil // an observed reading must carry a real sha
	}
	if state != "observed" {
		sha, committed = "", nil
	}
	obs := reportAt
	if obs.IsZero() || obs.After(now.Add(time.Minute)) {
		obs = now
	}
	_, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET deploy_state=?, deploy_sha=?, deploy_committed_at=?,
 deploy_timer=?, deploy_last_trigger=?, deploy_observed_at=?
 WHERE hid=? AND (deploy_observed_at IS NULL OR deploy_observed_at <= ?)`,
		state, sha, committed, validDeployTimer(facts["deploy.timer_active"]), trigger, ts(obs.UTC()), hid, ts(obs.UTC()))
	return err
}

func scanDeploy(state, sha, committed, timer, trigger, observed sql.NullString) (*model.DeployObservation, error) {
	if !state.Valid || !observed.Valid {
		return nil, nil
	}
	obs, err := parseTS(observed.String)
	if err != nil {
		return nil, err
	}
	d := &model.DeployObservation{State: state.String, Sha: sha.String, Timer: timer.String, ObservedAt: obs}
	if d.CommittedAt, err = parseNullTS(committed); err != nil {
		return nil, err
	}
	if d.LastTrigger, err = parseNullTS(trigger); err != nil {
		return nil, err
	}
	return d, nil
}
