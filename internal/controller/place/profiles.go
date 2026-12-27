package place

import (
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Profile is one workload row of the inter-host placement policy
// (the fleet standard, "Placement policy"): the classes a request of
// that kind needs, the classes it must never land on, and whether a later
// agent request may preempt it.
type Profile struct {
	Name        string
	Require     map[string]string // axis -> class, MatchClass syntax
	Forbid      map[string]string // axis -> class; a host whose label matches is rejected
	Preemptible bool
	// PreferCaller defaults prefer_hid to the caller's own host.
	PreferCaller bool
	// Marathon counts against MarathonSeatShare of the fleet's seats.
	Marathon bool
	// Refuse, when set, means the controller never places this profile and
	// says why (the work belongs to another plane).
	Refuse string
}

// MarathonSeatShare is the largest share of the fleet's total seats that
// marathon placements may hold at once ("at most 70% of total seats to one
// marathon; the rest stays for interactive sessions and gates").
const MarathonSeatShare = 0.70

// Profiles is the closed profile vocabulary. tag:mobile hosts are never
// chosen by any profile: Eligible already rejects every tag but agent-host,
// which is stricter than the policy table's "unless the request names them"
// (kept on purpose: tag:mobile is not dispatchable).
var Profiles = map[string]Profile{
	"interactive": {Name: "interactive", Require: map[string]string{"mem": "m+"}, PreferCaller: true},
	"marathon": {
		Name: "marathon", Marathon: true,
		Require: map[string]string{"mem": "l+", "host": "alwayson", "net": "direct"},
		Forbid:  map[string]string{"net": "relay", "cpu": "low"}, // cpu=low is how the probe reads a host on battery
	},
	"codex-loop": {Name: "codex-loop", Require: map[string]string{"mem": "l+", "host": "alwayson", "st": "local"}},
	"gate":       {Name: "gate", Require: map[string]string{"cpu": "std+", "host": "alwayson"}, Preemptible: true},
	"inference":  {Name: "inference", Require: map[string]string{"gpu": "cuda:>=10"}, Preemptible: true},
	"preprocess": {
		Name: "preprocess", Require: map[string]string{"st": "obj", "net": "direct"},
		Forbid: map[string]string{"net": "relay"}, Preemptible: true,
	},
	"backup": {Name: "backup", Refuse: "profile backup runs on tag:svc hosts (btrbk pulls), which the controller never places on"},
}

// ProfileNames lists the profile vocabulary in order, for error messages.
func ProfileNames() []string {
	names := make([]string, 0, len(Profiles))
	for n := range Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ExpandProfile returns req with its profile applied: profile classes fill
// every axis the request did not name (an explicit class wins), forbidden
// classes are added to Forbid (an explicit forbid for the same axis wins),
// and Preemptible takes the profile's value when the request left it unset.
// A request with no profile is returned unchanged. An unknown or refused
// profile is an error, and the request must not be placed.
func ExpandProfile(req model.Request) (model.Request, error) {
	if req.Profile == "" {
		return req, nil
	}
	p, ok := Profiles[req.Profile]
	if !ok {
		return req, fmt.Errorf("unknown profile (want one of %s)", strings.Join(ProfileNames(), ", "))
	}
	if p.Refuse != "" {
		return req, fmt.Errorf("%s", p.Refuse)
	}
	classes := maps.Clone(req.Classes)
	if classes == nil && len(p.Require) > 0 {
		classes = map[string]string{}
	}
	for a, v := range p.Require {
		if _, set := classes[a]; !set {
			classes[a] = v
		}
	}
	req.Classes = classes
	forbid := maps.Clone(req.Forbid)
	if forbid == nil && len(p.Forbid) > 0 {
		forbid = map[string]string{}
	}
	for a, v := range p.Forbid {
		if _, set := forbid[a]; !set {
			forbid[a] = v
		}
	}
	req.Forbid = forbid
	if req.Preemptible == nil {
		v := p.Preemptible
		req.Preemptible = &v
	}
	return req, nil
}

// MarathonCap is the number of seats marathon placements may hold: floor of
// MarathonSeatShare of the seats every agent-host snapshot published.
func MarathonCap(snaps []model.HostSnapshot) (cap, total int) {
	for _, s := range snaps {
		if s.Host.Tag != model.TagAgentHost {
			continue
		}
		total += max(s.SeatsTotal, 0)
	}
	return int(math.Floor(MarathonSeatShare * float64(total))), total
}

// MarathonAdmits reports whether one more marathon placement fits under the
// cap with active marathon placements already holding seats, and the refusal
// reason when it does not.
func MarathonAdmits(snaps []model.HostSnapshot, active int) (bool, string) {
	cap, total := MarathonCap(snaps)
	if active+1 > cap {
		return false, fmt.Sprintf("quota: marathon cap %d of %d seats (%.0f%%) reached, %d marathon placements active",
			cap, total, MarathonSeatShare*100, active)
	}
	return true, ""
}
