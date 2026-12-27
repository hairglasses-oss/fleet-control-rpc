// Package place decides which host may run a request. Everything here is a pure function of its arguments: snapshots come
// from the store, the clock comes in as a parameter, and the verification
// receipt comes in as a value (ReadReceipt is the only function that touches
// the filesystem, and only to read one file).
//
// UNKNOWN never matches. A label whose value starts with "unknown:" (the
// probe could not measure the axis) satisfies no class, a receipt that cannot
// be read, parsed, recomputed or is not a fresh PASS makes the host
// ineligible, and a missing heartbeat or stale label is a rejection, never a
// guess. A host is placeable only on positive evidence.
//
// Eligible records every failing reason, not just the first, so a Decision
// explains each rejected host in full. Rank orders the eligible candidates by
// a fixed, total rule so the same inputs always choose the same host.
package place

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// unknownPrefix marks a label value the probe could not measure.
const unknownPrefix = "unknown:"

// axes are the six label axes in the order checks report them.
var axes = []string{"cpu", "mem", "gpu", "host", "net", "st"}

func knownAxis(a string) bool {
	for _, x := range axes {
		if x == a {
			return true
		}
	}
	return false
}

var cpuRank = map[string]int{"low": 1, "std": 2, "perf": 3}
var memRank = map[string]int{"m": 1, "l": 2, "xl": 3}
var netRank = map[string]int{"relay": 1, "direct": 2, "lan": 3}

func matchRanked(rank map[string]int, want, have string) (bool, string) {
	if want == have {
		return true, ""
	}
	if strings.HasSuffix(want, "+") {
		wBase := strings.TrimSuffix(want, "+")
		wTier, okW := rank[wBase]
		hTier, okH := rank[have]
		if okW && okH && hTier >= wTier {
			return true, ""
		}
		return false, "have " + have
	}
	return false, "have " + have
}

// MatchClass is the class predicate: does the host label value have satisfy
// the requested value want on axis? The second result is a short detail for
// the rejection reason, empty when the class matches.
//
//	cpu, mem, host, net  exact string equality; cpu/mem/net support '+' suffix tier matching,
//	                     and net=direct is satisfied by net=lan
//	st                   want is a comma list; every item must be in have's list
//	gpu                  "none" = "none"; "cuda" = any "cuda:<n>"; "cuda:>=N" =
//	                     "cuda:<m>" with m >= N; "cuda:N" = "cuda:N" exactly
//
// A have starting "unknown:" never matches. An unknown axis never matches.
func MatchClass(axis, want, have string) (bool, string) {
	if !knownAxis(axis) {
		return false, "unknown axis"
	}
	if strings.HasPrefix(have, unknownPrefix) {
		return false, "unknown"
	}
	switch axis {
	case "st":
		return matchST(want, have)
	case "gpu":
		return matchGPU(want, have)
	case "cpu":
		return matchRanked(cpuRank, want, have)
	case "mem":
		return matchRanked(memRank, want, have)
	case "net":
		if want == "direct" && have == "lan" {
			return true, ""
		}
		return matchRanked(netRank, want, have)
	default:
		if want == have {
			return true, ""
		}
		return false, "have " + have
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func matchST(want, have string) (bool, string) {
	haveSet := map[string]bool{}
	for _, h := range splitList(have) {
		haveSet[strings.TrimPrefix(h, "st.")] = true
	}
	var missing []string
	for _, w := range splitList(want) {
		if !haveSet[strings.TrimPrefix(w, "st.")] {
			missing = append(missing, w)
		}
	}
	if len(missing) > 0 {
		return false, "missing " + strings.Join(missing, ",")
	}
	return true, ""
}

// parseCuda returns n for "cuda:<n>"; ok false when have is not that shape.
func parseCuda(s string) (int, bool) {
	rest, found := strings.CutPrefix(s, "cuda:")
	if !found {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func matchGPU(want, have string) (bool, string) {
	const malformed = "malformed gpu class"
	if want == "none" {
		if have == "none" {
			return true, ""
		}
		return false, "have " + have
	}
	if want != "cuda" && !strings.HasPrefix(want, "cuda:") {
		return false, malformed
	}
	if have == "none" {
		return false, "have none"
	}
	m, ok := parseCuda(have)
	if !ok {
		return false, malformed
	}
	if want == "cuda" {
		return true, ""
	}
	spec := strings.TrimPrefix(want, "cuda:")
	if ge, isGE := strings.CutPrefix(spec, ">="); isGE {
		n, err := strconv.Atoi(ge)
		if err != nil || n < 0 {
			return false, malformed
		}
		if m >= n {
			return true, ""
		}
		return false, fmt.Sprintf("have %s, want at least %d", have, n)
	}
	n, err := strconv.Atoi(spec)
	if err != nil || n < 0 {
		return false, malformed
	}
	if m == n {
		return true, ""
	}
	return false, "have " + have
}

func ageString(d time.Duration) string {
	return d.Round(time.Second).String()
}

// Eligible evaluates one host snapshot against a request at time now, with
// the host's verification receipt rc already read, under the compiled-in
// placement exclusion alone. See EligibleWith.
func Eligible(snap model.HostSnapshot, req model.Request, now time.Time, rc Receipt) model.Candidate {
	return EligibleWith(snap, req, now, rc, exclude.Policy{})
}

// Limits are controller-configured placement limits beyond the compiled-in
// ones. The zero value turns every one of them off.
type Limits struct {
	// MaxSessionsPerCPU caps a host's live sessions at
	// ceil(MaxSessionsPerCPU * nproc); 0 is off.
	MaxSessionsPerCPU float64
}

// SessionCap is the session cap for nproc CPUs; 0 when off or nproc unknown.
func (l Limits) SessionCap(nproc int) int {
	if l.MaxSessionsPerCPU <= 0 || nproc <= 0 || math.IsNaN(l.MaxSessionsPerCPU) || math.IsInf(l.MaxSessionsPerCPU, 0) {
		return 0
	}
	c := int(math.Ceil(l.MaxSessionsPerCPU * float64(nproc)))
	if c < 1 {
		c = 1
	}
	return c
}

// EligibleWith is Eligible under the exclusion policy ex. It returns the
// candidate record with every failing reason, in check order:
//
//  0. the host is excluded (placement exclusion; ex.Check, never overridable by the request)
//  1. host state is not active
//     1b. a maintenance window on the host blocks a placement made now
//  2. never verified; receipt not OK (its reason)
//  3. tag is not agent-host
//  4. a label for a requested axis is missing; any present label is stale
//  5. heartbeat missing or older than the lease TTL
//  6. a requested class is not met
//  7. no free seat
//  8. the host is saturated: load1/nproc or cpu PSI some-avg60 at or above the
//     model.Pressure* limits. A value the agent did not report is not a
//     rejection (an older agent reports no PSI). A host the request names in
//     PreferHid is exempt: the person asking is already on it.
//
// A PreferHid naming another host is not a rejection; it only feeds Rank, and
// Rank keeps only eligible candidates, so a PreferHid naming an excluded host
// cannot choose it.
func EligibleWith(snap model.HostSnapshot, req model.Request, now time.Time, rc Receipt, ex exclude.Policy) model.Candidate {
	return EligibleLimited(snap, req, now, rc, ex, Limits{})
}

// EligibleLimited is EligibleWith plus the configured Limits, checked last:
//
//  9. the host already runs ceil(MaxSessionsPerCPU * nproc) live sessions or
//     more. A stale session list or unknown nproc is not a rejection (the
//     candidate records sessions_unknown); PreferHid is exempt, as for 8.
func EligibleLimited(snap model.HostSnapshot, req model.Request, now time.Time, rc Receipt, ex exclude.Policy, lim Limits) model.Candidate {
	c := model.Candidate{
		Hid:       snap.Host.Hid,
		SeatsFree: snap.SeatsFree,
		Load1:     snap.Load1,
		NProc:     snap.NProc,

		CPUSomeAvg60: snap.Pressure.CPUSomeAvg60,
	}
	if l, ok := snap.Labels["host"]; ok && l.Value == "alwayson" {
		c.AlwaysOn = true
	}
	var reasons []string
	add := func(format string, a ...any) { reasons = append(reasons, fmt.Sprintf(format, a...)) }
	// note records the class of the first check that failed, so Cause names
	// the primary rejection even when later checks fail too.
	note := func(class string) {
		if c.Cause == "" && len(reasons) > 0 {
			c.Cause = class
		}
	}

	// 0. hard exclusion
	if why, excluded := ex.Check(snap.Host); excluded {
		reasons = append(reasons, why)
	}
	note("excluded")
	// 1. state
	if snap.Host.State != model.HostActive {
		add("state %s", snap.Host.State)
	}
	note("state")
	// 1b. maintenance window: one that starts within the scope runtime
	// backstop, or is in progress, refuses the host. PreferHid is not exempt.
	// A job that declares max_runtime_s may run in the gap before it.
	if m := snap.Maintenance; m != nil && m.BlocksRun(now, time.Duration(req.MaxRuntimeS)*time.Second) {
		add("maintenance %s from %s to %s", m.ID, m.Start.UTC().Format(time.RFC3339), m.End.UTC().Format(time.RFC3339))
	}
	note("maintenance")
	// 2. verification
	if snap.Host.VerifiedAt == nil {
		add("unverified")
	}
	if rc.OK && rc.Waiver != "" {
		c.ReceiptWaiver = rc.Waiver
	}
	if !rc.OK {
		r := rc.Reason
		if r == "" {
			r = "receipt not ok"
		}
		reasons = append(reasons, r)
	}
	note("receipt")
	// 3. tag
	if snap.Host.Tag != model.TagAgentHost {
		add("tag %s", snap.Host.Tag)
	}
	note("tag")
	// 4. labels: requested axes must exist, every present label must be fresh.
	reqAxes := make([]string, 0, len(req.Classes))
	for a := range req.Classes {
		reqAxes = append(reqAxes, a)
	}
	sort.Strings(reqAxes)
	missing := map[string]bool{}
	for _, a := range reqAxes {
		if !knownAxis(a) {
			continue // reported by MatchClass in check 6
		}
		if _, ok := snap.Labels[a]; !ok {
			missing[a] = true
			add("label %s missing", a)
		}
	}
	var oldest time.Duration
	stale := false
	for _, a := range axes {
		l, ok := snap.Labels[a]
		if !ok {
			continue
		}
		if age := now.Sub(l.ObservedAt); age > model.LabelsFreshFor {
			stale = true
			if age > oldest {
				oldest = age
			}
		}
	}
	if stale {
		add("labels stale %s", ageString(oldest))
	}
	note("labels")
	// 5. heartbeat
	if snap.Host.LastHeartbeat == nil || now.Sub(*snap.Host.LastHeartbeat) > model.LeaseTTL {
		add("heartbeat stale")
	}
	note("heartbeat")
	// 6. classes
	for _, a := range reqAxes {
		if missing[a] {
			continue
		}
		want := req.Classes[a]
		have := snap.Labels[a].Value
		if ok, detail := MatchClass(a, want, have); !ok {
			add("class %s=%s not met (%s)", a, want, detail)
		}
	}
	// 6b. forbidden classes: the host must positively NOT have them, so a
	// missing or unknown label on a forbidden axis rejects too.
	forbidAxes := make([]string, 0, len(req.Forbid))
	for a := range req.Forbid {
		forbidAxes = append(forbidAxes, a)
	}
	sort.Strings(forbidAxes)
	for _, a := range forbidAxes {
		bad := req.Forbid[a]
		l, ok := snap.Labels[a]
		switch {
		case !knownAxis(a):
			add("forbid %s=%s: unknown axis", a, bad)
		case !ok || strings.HasPrefix(l.Value, unknownPrefix):
			add("forbid %s=%s: label unknown", a, bad)
		default:
			if hit, _ := MatchClass(a, bad, l.Value); hit {
				add("class %s=%s forbidden (have %s)", a, bad, l.Value)
			}
		}
	}
	note("class")
	// 6c. tool: a request by tool needs the host's tool facts fresh and
	// the tool present (headless for a prompt or a job).
	if why := toolReason(snap, req, now); why != "" {
		add("%s", why)
	}
	note("tool")
	// 6d. secrets: a request with op:// env needs the host's op-sa route
	// ready, or the agent would refuse the launch after the seat was taken.
	if why := secretReason(snap, req, now); why != "" {
		add("%s", why)
	}
	note("secret")
	// 7. seat
	if snap.SeatsFree <= 0 {
		add("no free seat")
	}
	note("seats")
	// 8. host pressure
	if req.PreferHid == "" || req.PreferHid != snap.Host.Hid {
		if r, ok := model.LoadPerCPU(snap.Load1, snap.NProc); ok && r >= model.PressureMaxLoadPerCPU {
			add("host pressure: load per cpu %.2f >= %.2f", r, model.PressureMaxLoadPerCPU)
		}
		if p := snap.Pressure.CPUSomeAvg60; p != nil && *p >= model.PressureMaxCPUAvg60 {
			add("host pressure: cpu some avg60 %.1f >= %.1f", *p, model.PressureMaxCPUAvg60)
		}
	}
	note("pressure")
	// 9. per-host session cap
	if lim.MaxSessionsPerCPU > 0 {
		c.LiveSessions = snap.LiveSessions
		c.SessionCap = lim.SessionCap(snap.NProc)
		switch {
		case c.SessionCap == 0 || snap.LiveSessions == nil:
			c.SessionsUnknown = true
		case req.PreferHid != "" && req.PreferHid == snap.Host.Hid:
		case *snap.LiveSessions >= c.SessionCap:
			add("host sessions: %d >= %d (%g per cpu on %d cpus)", *snap.LiveSessions, c.SessionCap, lim.MaxSessionsPerCPU, snap.NProc)
		}
	}
	note("sessions")
	c.Reasons = reasons
	c.Eligible = len(reasons) == 0
	return c
}

func loadRatio(c model.Candidate) float64 {
	if c.NProc <= 0 || math.IsNaN(c.Load1) {
		return math.Inf(1)
	}
	return c.Load1 / float64(c.NProc)
}

// Rank keeps the eligible candidates and orders them: PreferHid first; for a
// request estimated over model.LongRunPrefersOn, host=alwayson before others;
// then more free seats; then lower load1/nproc (nproc <= 0 counts as infinite
// load); then hid ascending. The input slice is not modified.
func Rank(cands []model.Candidate, req model.Request) []model.Candidate {
	out := make([]model.Candidate, 0, len(cands))
	for _, c := range cands {
		if c.Eligible {
			out = append(out, c)
		}
	}
	long := req.DurationEst > model.LongRunPrefersOn
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if req.PreferHid != "" {
			ap, bp := a.Hid == req.PreferHid, b.Hid == req.PreferHid
			if ap != bp {
				return ap
			}
		}
		if long && a.AlwaysOn != b.AlwaysOn {
			return a.AlwaysOn
		}
		if a.SeatsFree != b.SeatsFree {
			return a.SeatsFree > b.SeatsFree
		}
		if la, lb := loadRatio(a), loadRatio(b); la != lb {
			return la < lb
		}
		return a.Hid < b.Hid
	})
	return out
}

// Decide evaluates every snapshot (candidates keep input order), ranks the
// eligible ones and records the choice. receipt supplies the verification
// receipt for a host id; a nil receipt func counts every host as having none.
// Decide applies the compiled-in placement exclusion; DecideWith adds the
// registry-derived one.
func Decide(snaps []model.HostSnapshot, req model.Request, now time.Time, receipt func(hid string) Receipt) model.Decision {
	return DecideWith(snaps, req, now, receipt, exclude.Policy{})
}

// DecideWith is Decide under the exclusion policy ex.
func DecideWith(snaps []model.HostSnapshot, req model.Request, now time.Time, receipt func(hid string) Receipt, ex exclude.Policy) model.Decision {
	return DecideLimited(snaps, req, now, receipt, ex, Limits{})
}

// DecideLimited is DecideWith under the configured Limits.
func DecideLimited(snaps []model.HostSnapshot, req model.Request, now time.Time, receipt func(hid string) Receipt, ex exclude.Policy, lim Limits) model.Decision {
	d := model.Decision{At: now, Candidates: make([]model.Candidate, 0, len(snaps))}
	for _, s := range snaps {
		var rc Receipt
		if receipt != nil {
			rc = receipt(s.Host.Hid)
		} else {
			rc = Receipt{Host: s.Host.Hid, Reason: "receipt missing"}
		}
		d.Candidates = append(d.Candidates, EligibleLimited(s, req, now, rc, ex, lim))
	}
	ranked := Rank(d.Candidates, req)
	if len(ranked) == 0 {
		d.Reason = "no eligible host"
		return d
	}
	d.Chosen = ranked[0].Hid
	d.Reason = "rank: seats_free desc, load1/nproc asc, hid"
	if req.DurationEst > model.LongRunPrefersOn {
		d.Reason += " prefer alwayson"
	}
	if req.PreferHid != "" && d.Chosen == req.PreferHid {
		d.Reason += " prefer hid " + req.PreferHid
	}
	return d
}
