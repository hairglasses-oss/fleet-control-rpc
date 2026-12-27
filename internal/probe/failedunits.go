package probe

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Failed-unit facts. Each probe lists the host's failed systemd units in
// two scopes, the agent user's manager ("user") and the system manager
// ("system"), and publishes, per scope:
//
//	units.failed.<scope>.state  ok | unknown
//	units.failed.<scope>.count  total failed units systemd listed
//	units.failed.<scope>.<NN>   "<unit> <since>" for the first FailedUnitsCap
//	                            units (NN = 00..), since = when the unit
//	                            entered its current state (StateChangeTimestamp,
//	                            RFC 3339 UTC) or "-" when systemd did not say
//	units.failed.checked_at     RFC 3339 time of the observation
//
// The controller (internal/controller/store/failedunits.go) turns successive
// reports into episodes: first seen, last seen, recovered. state=unknown
// (systemctl failed or printed a line that is not a unit) tells it nothing,
// so no unit is ever marked recovered from a probe that could not look.
//
// Only list-units and show are run, each bounded by deployCmdTimeout. arg0 is
// "list-units" or "show" so FixtureSource fixtures for other systemctl calls
// (deploy's timer read uses arg0 --user) never answer these.

// FailedUnitsCap bounds the per-scope unit list; count still carries the total.
const FailedUnitsCap = 32

// failedUnitNameRE accepts a systemd unit name with a known unit-type suffix
// (systemd caps names at 255 bytes). The escapes systemd itself writes
// (\x2d) are allowed; whitespace and control bytes are not.
var failedUnitNameRE = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]{1,240}\.(service|socket|target|device|mount|automount|swap|timer|path|slice|scope)$`)

// FailedUnitScopes is the scope vocabulary, in publication order.
var FailedUnitScopes = []string{"user", "system"}

func collectFailedUnits(ctx context.Context, src Source, now time.Time, facts map[string]string) {
	facts["units.failed.checked_at"] = now.UTC().Format(time.RFC3339)
	for _, scope := range FailedUnitScopes {
		units, ok := listFailedUnits(ctx, src, scope)
		pre := "units.failed." + scope + "."
		if !ok {
			facts[pre+"state"] = "unknown"
			continue
		}
		facts[pre+"state"] = "ok"
		facts[pre+"count"] = strconv.Itoa(len(units))
		if len(units) > FailedUnitsCap {
			units = units[:FailedUnitsCap]
		}
		since := failedUnitsSince(ctx, src, scope, units)
		for i, u := range units {
			v := "-"
			if t, ok := since[u]; ok {
				v = t.UTC().Format(time.RFC3339)
			}
			facts[pre+twoDigit(i)] = u + " " + v
		}
	}
}

func twoDigit(i int) string {
	if i < 10 {
		return "0" + strconv.Itoa(i)
	}
	return strconv.Itoa(i)
}

func scopeFlag(scope string) string {
	if scope == "user" {
		return "--user"
	}
	return "--system"
}

// listFailedUnits runs systemctl list-units --state=failed for one scope; ok is
// false when the command failed or any line is not "<unit> ..." with a valid
// unit name.
func listFailedUnits(ctx context.Context, src Source, scope string) (units []string, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, deployCmdTimeout)
	defer cancel()
	out, err := src.Run(ctx, "systemctl", "list-units", scopeFlag(scope), "--state=failed",
		"--plain", "--no-legend", "--no-pager", "--full")
	if err != nil {
		return nil, false
	}
	seen := map[string]bool{}
	units = []string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		name := strings.TrimPrefix(f[0], "●")
		if name == "" && len(f) > 1 {
			name = f[1]
		}
		if !failedUnitNameRE.MatchString(name) {
			return nil, false
		}
		if !seen[name] {
			seen[name] = true
			units = append(units, name)
		}
	}
	return units, true
}

// failedUnitsSince reads StateChangeTimestamp for the listed units in one show
// call. A unit that is missing, not failed, or carries no UTC timestamp is left
// out (published as "-").
func failedUnitsSince(ctx context.Context, src Source, scope string, units []string) map[string]time.Time {
	got := map[string]time.Time{}
	if len(units) == 0 {
		return got
	}
	ctx, cancel := context.WithTimeout(ctx, deployCmdTimeout)
	defer cancel()
	args := append([]string{"show", scopeFlag(scope), "--timestamp=utc", "-p", "Id,ActiveState,StateChangeTimestamp"}, units...)
	out, err := src.Run(ctx, "systemctl", args...)
	if err != nil {
		return got
	}
	want := map[string]bool{}
	for _, u := range units {
		want[u] = true
	}
	for _, block := range strings.Split(string(out), "\n\n") {
		props := map[string]string{}
		for _, line := range strings.Split(block, "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				props[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		id := props["Id"]
		if !want[id] || props["ActiveState"] != "failed" {
			continue
		}
		v := props["StateChangeTimestamp"]
		if !strings.HasSuffix(v, " UTC") {
			continue
		}
		if t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", v); err == nil {
			got[id] = t.UTC()
		}
	}
	return got
}
