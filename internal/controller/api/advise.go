package api

import (
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// SchemaAdvise is the GET /v1/advise document schema.
const SchemaAdvise = "fleet.advise.v1"

// loadView is one host's load and PSI as of its last heartbeat. A null field
// was not reported; it never stands for zero. fresh is false once the reading
// is older than the lease TTL: a stale reading describes a host that may have
// stopped reporting, so a reader must not rank on it.
type loadView struct {
	Load1        float64   `json:"load1"`
	NProc        int       `json:"nproc"`
	PerCPU       *float64  `json:"per_cpu"`
	CPUSomeAvg10 *float64  `json:"cpu_some_avg10"`
	CPUSomeAvg60 *float64  `json:"cpu_some_avg60"`
	MemSomeAvg10 *float64  `json:"mem_some_avg10"`
	IOSomeAvg10  *float64  `json:"io_some_avg10"`
	ObservedAt   time.Time `json:"observed_at"`
	AgeS         int64     `json:"age_s"`
	Fresh        bool      `json:"fresh"`
	// LiveSessions is how many sessions the host's relay last listed; null
	// when that list is stale.
	LiveSessions *int `json:"live_sessions"`
}

func loadFor(sn model.HostSnapshot, sessions int, sessionsStale bool, now time.Time) *loadView {
	hb := sn.Host.LastHeartbeat
	if hb == nil {
		return nil
	}
	age := now.Sub(*hb)
	v := &loadView{
		Load1: sn.Load1, NProc: sn.NProc,
		CPUSomeAvg10: sn.Pressure.CPUSomeAvg10, CPUSomeAvg60: sn.Pressure.CPUSomeAvg60,
		MemSomeAvg10: sn.Pressure.MemSomeAvg10, IOSomeAvg10: sn.Pressure.IOSomeAvg10,
		ObservedAt: hb.UTC(), AgeS: int64(age / time.Second), Fresh: age <= model.LeaseTTL,
	}
	if r, ok := model.LoadPerCPU(sn.Load1, sn.NProc); ok {
		v.PerCPU = &r
	}
	if !sessionsStale {
		n := sessions
		v.LiveSessions = &n
	}
	return v
}

// Advise verdicts. unknown is never eligible: the controller could not read
// what it needs to call the host quiet.
const (
	adviseEligible   = "eligible"
	adviseIneligible = "ineligible"
	adviseUnknown    = "unknown"
)

type adviseLimits struct {
	MaxLoadPerCPU   float64 `json:"max_load_per_cpu"`
	MaxCPUSomeAvg60 float64 `json:"max_cpu_some_avg60"`
	MaxSessions     *int    `json:"max_sessions"`
	RequireVerified bool    `json:"require_verified"`
	// Margin is the hysteresis band: a host that became quiet stays
	// quiet until a sample reaches a limit times (1+Margin).
	Margin float64 `json:"margin"`
	// MinStableS, when set, also requires the host to have been quiet for at
	// least this many seconds.
	MinStableS *int `json:"min_stable_s"`
	// Provider (query provider=claude|codex) makes a host whose judged
	// state for that provider is walled ineligible. Absent, nothing about the
	// verdicts, the ranking or the pick changes.
	Provider string `json:"provider,omitempty"`
	// PreferKnown (query prefer_known=1, needs provider=) ranks eligible
	// rows whose judged provider state is ok before those whose state is
	// unknown. It only reorders: no verdict, limit, margin or hold changes.
	// Absent, the field is omitted and the ranking is as it was.
	PreferKnown bool `json:"prefer_known,omitempty"`
}

// Hysteresis defaults and bounds. adviseMaxStable stays inside sampleWindow.
const (
	adviseDefaultMargin = 0.1
	adviseMaxStable     = 1200
)

type adviseRow struct {
	Hid          string    `json:"hid"`
	RegistryName string    `json:"registry_name"`
	Verdict      string    `json:"verdict"`
	Reasons      []string  `json:"reasons"`
	State        string    `json:"state"`
	Verified     bool      `json:"verified"`
	Load         *loadView `json:"load"`
	// StableForS is how long the host has been quiet by the hysteresis rule,
	// in seconds; 0 when it is not quiet; null when the controller holds no
	// load history for it yet (a restart forgets it) or a value is unread.
	StableForS *int64 `json:"stable_for_s"`
	// HeldByMargin is true when the latest reading is at or over a limit but
	// under limit*(1+margin) and the host was quiet before: it stays eligible.
	HeldByMargin bool `json:"held_by_margin"`
	// Reserved is the weight of the host's live reservations, counted as
	// reserveLoad load and one live session per unit until they expire.
	Reserved     int           `json:"reserved"`
	Reservations []reservation `json:"reservations"`
	// PerCPUWithReservations is per_cpu plus the reservations' load; null
	// when nothing is reserved or nproc is unknown. Eligible rows rank on it.
	PerCPUWithReservations *float64 `json:"per_cpu_with_reservations"`
	// Providers is the host's judged provider-walled state. It is only
	// displayed unless the caller passed provider=.
	Providers providersView `json:"providers"`
}

type adviseDoc struct {
	Schema      string       `json:"schema"`
	GeneratedAt time.Time    `json:"generated_at"`
	Limits      adviseLimits `json:"limits"`
	// Pick is the eligible host with the lowest load per CPU; null when none
	// is eligible.
	Pick *string     `json:"pick"`
	Rows []adviseRow `json:"rows"`
	Note string      `json:"note"`
}

const adviseNote = "advice only: nothing is placed, leased or launched, and a pick is not a placement decision; " +
	"POST /v1/run still applies every admission check"

// adviseOne is the verdict for one host. The order is fixed: hard facts about
// the host first (excluded, tag, state), then what could not be read
// (unknown), then the limits.
func (s *Server) adviseOne(sn model.HostSnapshot, sessions int, sessionsStale bool, lim adviseLimits, now time.Time,
	hist []loadSample, resv []reservation, provs providersView,
) adviseRow {
	h := sn.Host
	row := adviseRow{
		Hid: h.Hid, RegistryName: h.RegistryName, State: h.State, Verified: h.VerifiedAt != nil,
		Reasons: []string{}, Load: loadFor(sn, sessions, sessionsStale, now),
		Reserved: weightOf(resv), Reservations: sortReservations(resv),
		Providers: provs,
	}
	var hard, unknown []string
	if why, excluded := s.Exclude.Check(h); excluded {
		hard = append(hard, why)
	}
	if h.Tag != model.TagAgentHost {
		hard = append(hard, "tag "+h.Tag)
	}
	if h.State != model.HostActive && h.State != model.HostUnverified {
		hard = append(hard, "state "+h.State)
	}
	if lim.RequireVerified && h.VerifiedAt == nil {
		hard = append(hard, "unverified")
	}
	l := row.Load
	switch {
	case l == nil:
		unknown = append(unknown, "no heartbeat")
	case !l.Fresh:
		unknown = append(unknown, "heartbeat stale "+(time.Duration(l.AgeS)*time.Second).String())
	default:
		var over []string // limits the latest single reading is at or over
		if l.PerCPU == nil {
			unknown = append(unknown, "nproc unknown")
		} else if *l.PerCPU >= lim.MaxLoadPerCPU {
			over = append(over, "load per cpu "+fmtF(*l.PerCPU, 2)+" >= "+fmtF(lim.MaxLoadPerCPU, 2))
		}
		if l.CPUSomeAvg60 == nil {
			unknown = append(unknown, "cpu pressure not reported")
		} else if *l.CPUSomeAvg60 >= lim.MaxCPUSomeAvg60 {
			over = append(over, "cpu some avg60 "+fmtF(*l.CPUSomeAvg60, 1)+" >= "+fmtF(lim.MaxCPUSomeAvg60, 1))
		}
		loadLimit := lim.MaxLoadPerCPU
		if l.PerCPU != nil && l.CPUSomeAvg60 != nil {
			if historyMatches(hist, sn.Host.LastHeartbeat) {
				quiet, since := quietState(hist, lim.MaxLoadPerCPU, lim.MaxCPUSomeAvg60, lim.Margin)
				st := int64(0)
				if quiet {
					st = int64(now.Sub(since) / time.Second)
					row.HeldByMargin = len(over) > 0
					loadLimit = lim.MaxLoadPerCPU * (1 + lim.Margin)
				} else {
					hard = append(hard, over...)
					if len(over) == 0 {
						hard = append(hard, "not quiet in the recent samples")
					}
				}
				row.StableForS = &st
			} else {
				hard = append(hard, over...)
			}
			if row.Reserved > 0 && sn.NProc > 0 {
				eff := *l.PerCPU + float64(row.Reserved)*reserveLoad/float64(sn.NProc)
				row.PerCPUWithReservations = &eff
				if len(hard) == 0 && eff >= loadLimit {
					hard = append(hard, "load per cpu with "+strconv.Itoa(row.Reserved)+" reserved "+fmtF(eff, 2)+" >= "+fmtF(loadLimit, 2))
				}
			}
			if lim.MinStableS != nil && len(hard) == 0 {
				if row.StableForS == nil {
					unknown = append(unknown, "no load history yet for min_stable_s")
				} else if *row.StableForS < int64(*lim.MinStableS) {
					hard = append(hard, "quiet for "+strconv.FormatInt(*row.StableForS, 10)+"s < "+strconv.Itoa(*lim.MinStableS)+"s")
				}
			}
		}
		if lim.MaxSessions != nil {
			if l.LiveSessions == nil {
				unknown = append(unknown, "session list stale")
			} else if n := *l.LiveSessions + row.Reserved; n >= *lim.MaxSessions {
				why := "live sessions " + strconv.Itoa(*l.LiveSessions)
				if row.Reserved > 0 {
					why += " + " + strconv.Itoa(row.Reserved) + " reserved"
				}
				hard = append(hard, why+" >= "+strconv.Itoa(*lim.MaxSessions))
			}
		}
	}
	// Only on request: a provider the host cannot currently run is a hard fact.
	// unknown and ok are left exactly as they were.
	if lim.Provider != "" {
		if pv := provs[lim.Provider]; pv.State == model.ProviderWalled {
			hard = append(hard, "provider "+lim.Provider+" walled: "+pv.Reason)
		}
	}
	switch {
	case len(hard) > 0:
		row.Verdict, row.Reasons = adviseIneligible, append(hard, unknown...)
	case len(unknown) > 0:
		row.Verdict, row.Reasons = adviseUnknown, unknown
	default:
		row.Verdict = adviseEligible
	}
	return row
}

func fmtF(v float64, prec int) string { return strconv.FormatFloat(v, 'f', prec, 64) }

// historyMatches says the newest sample is the heartbeat the snapshot holds,
// so the hysteresis runs on the same reading the row shows.
func historyMatches(hist []loadSample, hb *time.Time) bool {
	if len(hist) == 0 || hb == nil {
		return false
	}
	d := hist[len(hist)-1].At.Sub(*hb)
	return d <= 5*time.Second && d >= -5*time.Second
}

// rankPerCPU is the load a row ranks on: with reservations when any.
func rankPerCPU(r adviseRow) float64 {
	if r.PerCPUWithReservations != nil {
		return *r.PerCPUWithReservations
	}
	return *r.Load.PerCPU
}

// providerKnownRank is 0 for a row whose judged state for provider is ok and 1
// otherwise (unknown; a walled row is never eligible so never compared here).
func providerKnownRank(r adviseRow, provider string) int {
	if r.Providers[provider].State == model.ProviderOK {
		return 0
	}
	return 1
}

func adviseRank(v string) int {
	switch v {
	case adviseEligible:
		return 0
	case adviseUnknown:
		return 1
	}
	return 2
}

// parseAdviseLimits reads the optional query limits. Every one must be a
// positive number; anything else is a 400 rather than a silently ignored limit.
func parseAdviseLimits(r *http.Request) (adviseLimits, string) {
	lim := defaultAdviseLimits()
	q := r.URL.Query()
	for k := range q {
		switch k {
		case "max_load_per_cpu", "max_cpu_some_avg60", "max_sessions", "verified", "margin", "min_stable_s", "provider", "prefer_known":
		default:
			return lim, "unknown parameter " + k
		}
	}
	if vs, ok := q["provider"]; ok {
		if len(vs) != 1 || !model.ValidProviderName(vs[0]) {
			return lim, "provider must be claude or codex"
		}
		lim.Provider = vs[0]
	}
	if vs, ok := q["prefer_known"]; ok {
		if len(vs) != 1 || (vs[0] != "0" && vs[0] != "1") {
			return lim, "prefer_known must be 1 or 0"
		}
		if vs[0] == "1" {
			if lim.Provider == "" {
				return lim, "prefer_known needs provider=claude or provider=codex"
			}
			lim.PreferKnown = true
		}
	}
	if v := q.Get("max_load_per_cpu"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !(f > 0) || f > 1000 {
			return lim, "max_load_per_cpu must be a number above 0"
		}
		lim.MaxLoadPerCPU = f
	}
	if v := q.Get("max_cpu_some_avg60"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !(f > 0) || f > 100 {
			return lim, "max_cpu_some_avg60 must be a number above 0 and at most 100"
		}
		lim.MaxCPUSomeAvg60 = f
	}
	if v := q.Get("max_sessions"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return lim, "max_sessions must be an integer of at least 1"
		}
		lim.MaxSessions = &n
	}
	if v := q.Get("margin"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !(f >= 0) || f > 1 {
			return lim, "margin must be a number from 0 to 1"
		}
		lim.Margin = f
	}
	if v := q.Get("min_stable_s"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > adviseMaxStable {
			return lim, "min_stable_s must be an integer from 0 to 1200"
		}
		lim.MinStableS = &n
	}
	switch q.Get("verified") {
	case "", "0", "false":
	case "1", "true":
		lim.RequireVerified = true
	default:
		return lim, "verified must be 1 or 0"
	}
	return lim, ""
}

// handleAdvise answers "which host is quiet right now" from the heartbeats the
// controller already holds, so a session need not ssh to every host to ask.
// It reads only: no lease, seat or placement is touched.
func (s *Server) handleAdvise(w http.ResponseWriter, r *http.Request) {
	lim, bad := parseAdviseLimits(r)
	if bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	ctx := r.Context()
	now := s.now()
	snaps, err := s.visibleSnapshots(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	lists, err := s.loadSessionLists(ctx, snaps, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	provs, err := s.loadProviders(ctx, snaps, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.buildAdvise(snaps, lists, provs, lim, now))
}

// defaultAdviseLimits are the limits of a GET /v1/advise with no query.
func defaultAdviseLimits() adviseLimits {
	return adviseLimits{MaxLoadPerCPU: model.PressureMaxLoadPerCPU, MaxCPUSomeAvg60: model.PressureMaxCPUAvg60, Margin: adviseDefaultMargin}
}

// buildAdvise is the one place the advise rows are judged, ranked and a pick
// is made: GET /v1/advise and GET /v1/fleet (advise_pick) both call it, so the
// two can never disagree about the pick. It reads memory only.
func (s *Server) buildAdvise(snaps []model.HostSnapshot, lists map[string]sessionList, provs map[string]providersView, lim adviseLimits, now time.Time) adviseDoc {
	doc := adviseDoc{Schema: SchemaAdvise, GeneratedAt: now.UTC(), Limits: lim, Rows: []adviseRow{}, Note: adviseNote}
	for _, sn := range snaps {
		hid := sn.Host.Hid
		l := lists[hid]
		doc.Rows = append(doc.Rows, s.adviseOne(sn, len(l.Rows), l.Stale, lim, now, s.adv.history(hid, now), s.adv.reserved(hid, now), provs[hid]))
	}
	sort.SliceStable(doc.Rows, func(i, j int) bool {
		a, b := doc.Rows[i], doc.Rows[j]
		if ra, rb := adviseRank(a.Verdict), adviseRank(b.Verdict); ra != rb {
			return ra < rb
		}
		if a.Verdict == adviseEligible {
			// prefer_known: a provider state the controller read as ok ranks
			// before one it could not read. Only eligible rows are compared, so
			// the hysteresis (held_by_margin keeps a row eligible) is untouched.
			if lim.PreferKnown {
				if ka, kb := providerKnownRank(a, lim.Provider), providerKnownRank(b, lim.Provider); ka != kb {
					return ka < kb
				}
			}
			if pa, pb := rankPerCPU(a), rankPerCPU(b); pa != pb {
				return pa < pb
			}
			if *a.Load.CPUSomeAvg60 != *b.Load.CPUSomeAvg60 {
				return *a.Load.CPUSomeAvg60 < *b.Load.CPUSomeAvg60
			}
		}
		return a.Hid < b.Hid
	})
	if len(doc.Rows) > 0 && doc.Rows[0].Verdict == adviseEligible {
		hid := doc.Rows[0].Hid
		doc.Pick = &hid
	}
	return doc
}
