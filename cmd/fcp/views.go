package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// unknown is what a value that is absent or null prints as. It is never 0.
const unknown = "?"

func qs(s string) string {
	if s = strings.TrimSpace(clean(s)); s == "" {
		return unknown
	}
	return s
}

func qf(p *float64, prec int) string {
	if p == nil {
		return unknown
	}
	return strconv.FormatFloat(*p, 'f', prec, 64)
}

func qi(p *int) string {
	if p == nil {
		return unknown
	}
	return strconv.Itoa(*p)
}

func table(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 8, 2, ' ', 0) }

func row(tw *tabwriter.Writer, cells ...string) {
	for i, c := range cells {
		cells[i] = clean(c)
	}
	fmt.Fprintln(tw, strings.Join(cells, "\t"))
}

func parseTS(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
}

// age renders the span from t to ref compactly; unreadable input is "?".
func age(t, ref time.Time, ok bool) string {
	if !ok {
		return unknown
	}
	d := ref.Sub(t)
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-(n-1):])
}

// ---- fleet ----

type fleetCounts struct {
	Hosts              *int `json:"hosts"`
	Fresh              *int `json:"fresh"`
	Stale              *int `json:"stale"`
	Never              *int `json:"never"`
	Sessions           *int `json:"sessions"`
	SessionsStale      *int `json:"sessions_stale"`
	PlacementsActive   *int `json:"placements_active"`
	PlacementsQueued   *int `json:"placements_queued"`
	PlacementsStopping *int `json:"placements_stopping"`
}

type loadV struct {
	Load1        *float64 `json:"load1"`
	NProc        *int     `json:"nproc"`
	CPUSomeAvg10 *float64 `json:"cpu_some_avg10"`
	Fresh        *bool    `json:"fresh"`
}

type provV struct {
	State string `json:"state"`
}

type fleetHost struct {
	Hid      string `json:"hid"`
	State    string `json:"state"`
	Verified *bool  `json:"verified"`
	Excluded bool   `json:"excluded"`
	// ExcludedCode is the controller's short reason code for an excluded host;
	// empty from an older controller that does not send it.
	ExcludedCode    string `json:"excluded_code"`
	Tier            string `json:"tier"`
	HeartbeatStatus string `json:"heartbeat_status"`
	Load            *loadV `json:"load"`
	Seats           *struct {
		Total *int `json:"total"`
		Free  *int `json:"free"`
	} `json:"seats"`
	Sessions *struct {
		Count *int `json:"count"`
		Stale bool `json:"stale"`
	} `json:"sessions"`
	Providers   map[string]provV `json:"providers"`
	Freshness   string           `json:"freshness"`
	Liveness    string           `json:"liveness"`
	HeartbeatAt string           `json:"heartbeat_at"`
	Hotproc     *hotV            `json:"hotproc"`
	Gitsync     *syncV           `json:"gitsync"`
	Codexwall   *wallV           `json:"codexwall"`
	ComputeUnit *computeUnitV    `json:"compute_unit"`
}

type computeUnitV struct {
	Schema              string `json:"schema"`
	KVMAvailable        *bool  `json:"kvm_available"`
	CgroupIODelegated   *bool  `json:"cgroup_io_delegated"`
	ComputeUnitTier     string `json:"compute_unit_tier"`
	ADOTCollectorActive *bool  `json:"adot_collector_active"`
}

func qb(p *bool) string {
	if p == nil {
		return unknown
	}
	if *p {
		return "yes"
	}
	return "no"
}

// syncV is the controller's gitsync object; every
// field that can be null is a pointer so unknown is never read as 0.
type syncV struct {
	State     string `json:"state"`
	Stale     bool   `json:"stale"`
	Checkouts []struct {
		Name           string `json:"name"`
		State          string `json:"state"`
		Behind         *int   `json:"behind"`
		Ahead          *int   `json:"ahead"`
		OriginMainAgeS *int64 `json:"origin_main_age_s"`
		FetchProbe     struct {
			Verdict string `json:"verdict"`
		} `json:"fetch_probe"`
		Sync string `json:"sync"`
	} `json:"checkouts"`
}

// hotV is the controller's hotproc object;
// every field that can be null is a pointer so unknown is never read as 0.
type hotV struct {
	State string `json:"state"`
	Count *int   `json:"count"`
	Top   []struct {
		Pid    int     `json:"pid"`
		CPUPct *int    `json:"cpu_pct"`
		Comm   *string `json:"comm"`
		Etimes *int64  `json:"etimes"`
	} `json:"top"`
	// YoungCount is the short window: codex-named processes younger
	// than 24 h above 50% CPU; null from an older agent or controller.
	YoungCount *int `json:"young_count"`
	Stale      bool `json:"stale"`
}

type fleetDoc struct {
	GeneratedAt         string          `json:"generated_at"`
	Counts              *fleetCounts    `json:"counts"`
	AdvisePick          json.RawMessage `json:"advise_pick"`
	StoreBackup         *storeBackupV   `json:"store_backup"`
	Hosts               []fleetHost     `json:"hosts"`
	PlacementsTruncated bool            `json:"placements_truncated"`
}

type haltDoc struct {
	Halted     *bool  `json:"halted"`
	Reason     string `json:"reason"`
	RemainingS *int64 `json:"remaining_s"`
	FleetSteer *struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	} `json:"fleet_steer_halt"`
	PlacementsRefused *bool `json:"placements_refused"`
}

func providerSummary(m map[string]provV) string {
	if len(m) == 0 {
		return unknown
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		parts = append(parts, k+":"+qs(m[k].State))
	}
	return strings.Join(parts, " ")
}

func (h fleetHost) loadCell() string {
	if h.Load == nil {
		return unknown
	}
	s := qf(h.Load.Load1, 2) + "/" + qi(h.Load.NProc)
	if h.Load.NProc != nil && *h.Load.NProc <= 0 {
		s = qf(h.Load.Load1, 2) + "/" + unknown
	}
	if h.Load.Fresh != nil && !*h.Load.Fresh {
		s += "!"
	}
	return s
}

func (h fleetHost) seatsCell() string {
	// A host that never sent a heartbeat reports seats 0/0: that is unknown, not zero.
	if h.Seats == nil || h.HeartbeatAt == "" {
		return "?/?"
	}
	return qi(h.Seats.Free) + "/" + qi(h.Seats.Total)
}

func (h fleetHost) sessionsCell() string {
	if h.Sessions == nil || h.Sessions.Count == nil {
		return unknown
	}
	s := strconv.Itoa(*h.Sessions.Count)
	if h.Sessions.Stale {
		s += " (stale)"
	}
	return s
}

// hotAge renders a process age compactly: 31h, or 2d4h at 48 h and over; "?"
// when the age is unknown. hotproc lists only processes older than 24 h.
func hotAge(etimes *int64) string {
	if etimes == nil || *etimes < 0 {
		return unknown
	}
	h := *etimes / 3600
	switch {
	case h >= 48:
		return fmt.Sprintf("%dd%dh", h/24, h%24)
	case h < 1:
		return "<1h"
	}
	return fmt.Sprintf("%dh", h)
}

// hotCell is the HOT column: codex:N (pid P C% AGE) other:M. absent or a missing
// object is "?", error is "err", observed with count 0 is "0", a stale reading
// gets a trailing "!". top holds at most five entries, so when count is larger
// the other count gets a trailing "+".
func (h fleetHost) hotCell() string {
	hp := h.Hotproc
	if hp == nil {
		return unknown
	}
	var s string
	switch {
	case hp.State == "error":
		s = "err"
	case hp.State != "observed" || hp.Count == nil:
		s = unknown
	case *hp.Count == 0:
		s = "0"
	default:
		codex, other, best := 0, 0, -1
		for i, e := range hp.Top {
			if e.Comm != nil && strings.HasPrefix(*e.Comm, "codex") {
				codex++
				if best < 0 || (e.CPUPct != nil && (hp.Top[best].CPUPct == nil || *e.CPUPct > *hp.Top[best].CPUPct)) {
					best = i
				}
			} else {
				other++
			}
		}
		s = "codex:" + strconv.Itoa(codex)
		if best >= 0 {
			e := hp.Top[best]
			s += fmt.Sprintf(" (pid %d %s %s)", e.Pid, qpct(e.CPUPct), hotAge(e.Etimes))
		}
		s += " other:" + strconv.Itoa(other)
		if *hp.Count > len(hp.Top) {
			s += "+"
		}
	}
	// A young_count above 0 adds " young:N" before the stale mark.
	if hp.State == "observed" && hp.Count != nil && hp.YoungCount != nil && *hp.YoungCount > 0 {
		s += " young:" + strconv.Itoa(*hp.YoungCount)
	}
	if hp.Stale {
		s += "!"
	}
	return s
}

// syncRank orders the sync verdicts worst first: a checkout that cannot reach
// origin (the fault to fix) outranks one that is behind by a known count, which
// outranks one whose remote moved without a local fetch (remote-ahead, count
// unknown), which outranks one nobody could read.
func syncRank(sync string) int {
	switch sync {
	case "fetch-failed":
		return 4
	case "behind":
		return 3
	case "remote-ahead":
		return 2
	case "current":
		return 0
	}
	return 1
}

// syncName is the checkout name as shown in the cell: without the claude-
// prefix, at most 12 characters.
func syncName(n string) string {
	n = strings.TrimPrefix(n, "claude-")
	if len(n) > 12 {
		n = n[:12]
	}
	return qs(n)
}

// syncCounts is "-behind/+ahead origin <age>" for one checkout: commits
// origin/main has that HEAD lacks, commits HEAD has that origin/main lacks, and
// the age of the local origin/main ref (time since a fetch last moved it). An
// unread count or age is "?", never 0.
func syncCounts(behind, ahead *int, age *int64) string {
	n := func(p *int) string {
		if p == nil {
			return unknown
		}
		return strconv.Itoa(*p)
	}
	return "-" + n(behind) + "/+" + n(ahead) + " origin " + hotAge(age)
}

// syncCell is the SYNC column: ok when every checkout is current; else the
// worst one: "webapp BEHIND -4/+0 origin 2h" (checkout, BEHIND, commits
// behind/ahead of origin/main, age of the local origin/main ref),
// "harness fetch-auth-hang -0/+0 origin <1h", "harness REMOTE-AHEAD origin 3h"
// (origin moved since the last local fetch) or "scripts ?" (unreadable);
// a checkout that is absent or errored shows that. "?" when the host reports
// nothing (absent, no object, or an older controller without the field), "err"
// when the host's collector failed, and a trailing "!" when the reading is stale.
func (h fleetHost) syncCell() string {
	g := h.Gitsync
	if g == nil {
		return unknown
	}
	var s string
	switch {
	case g.State == "error":
		s = "err"
	case g.State != "observed" || len(g.Checkouts) == 0:
		s = unknown
	default:
		worst := 0
		for i, c := range g.Checkouts {
			r := syncRank(c.Sync)
			if r > syncRank(g.Checkouts[worst].Sync) ||
				(r == syncRank(g.Checkouts[worst].Sync) && c.Behind != nil && g.Checkouts[worst].Behind != nil && *c.Behind > *g.Checkouts[worst].Behind) {
				worst = i
			}
		}
		c := g.Checkouts[worst]
		switch c.Sync {
		case "current":
			s = "ok"
		case "behind":
			s = syncName(c.Name) + " BEHIND " + syncCounts(c.Behind, c.Ahead, c.OriginMainAgeS)
		case "remote-ahead":
			// HEAD matches the local origin/main ref, but origin moved: the
			// local counts are 0 and say nothing, so only the ref age shows.
			s = syncName(c.Name) + " REMOTE-AHEAD origin " + hotAge(c.OriginMainAgeS)
		case "fetch-failed":
			s = syncName(c.Name) + " " + qs(c.FetchProbe.Verdict) + " " + syncCounts(c.Behind, c.Ahead, c.OriginMainAgeS)
		default:
			switch c.State {
			case "absent":
				s = syncName(c.Name) + " absent"
			case "error":
				s = syncName(c.Name) + " err"
			default:
				s = syncName(c.Name) + " " + unknown
			}
		}
	}
	if g.Stale {
		s += "!"
	}
	return s
}

func qpct(p *int) string {
	if p == nil {
		return unknown
	}
	return strconv.Itoa(*p) + "%"
}

// silentExcluded reports an excluded host that has never sent a heartbeat and
// whose exclusion reason the controller named: expected silence, not a fault.
// An older controller sends no code, so such a row keeps today's output; an
// excluded host that does heartbeat keeps its real state and heartbeat age.
func (h fleetHost) silentExcluded() bool {
	return h.Excluded && h.ExcludedCode != "" && (h.Freshness == "NEVER" || h.noHeartbeatExpected())
}

func (h fleetHost) noHeartbeatExpected() bool {
	return h.HeartbeatAt == "" &&
		(h.HeartbeatStatus == "no-heartbeat-expected" || h.Freshness == "no-heartbeat-expected" || h.Liveness == "no-heartbeat-expected")
}

// stateCell is the STATE column.
func (h fleetHost) stateCell() string {
	if h.silentExcluded() {
		return "excluded (" + qs(h.ExcludedCode) + ")"
	}
	state := qs(h.State)
	if h.Excluded {
		state += " (excluded)"
	}
	return state
}

func (h fleetHost) heartbeatCell(ref time.Time, refOK bool) string {
	if h.noHeartbeatExpected() {
		return "n/a (no-heartbeat-expected)"
	}
	if h.silentExcluded() {
		return "n/a (excluded)"
	}
	if h.Freshness == "NEVER" {
		return "never"
	}
	t, ok := parseTS(h.HeartbeatAt)
	a := age(t, ref, ok && refOK)
	if h.Freshness == "STALE" {
		a += " (STALE)"
	}
	return a
}

func renderFleet(w io.Writer, d fleetDoc, halt *haltDoc, haltErr string) {
	ref, refOK := parseTS(d.GeneratedAt)
	tw := table(w)
	row(tw, "HOST", "STATE", "VERIFIED", "LOAD1/NPROC", "PSI-CPU10", "SEATS-FREE/TOTAL", "SESSIONS", "HOT", "SYNC", "WALL", "PROVIDERS", "HEARTBEAT")
	for _, h := range d.Hosts {
		ver := unknown
		if h.Verified != nil {
			ver = "no"
			if *h.Verified {
				ver = "yes"
			}
		}
		psi := unknown
		if h.Load != nil {
			psi = qf(h.Load.CPUSomeAvg10, 1)
		}
		row(tw, qs(h.Hid), h.stateCell(), ver, h.loadCell(), psi, h.seatsCell(), h.sessionsCell(), h.hotCell(), h.syncCell(), h.wallCell(),
			providerSummary(h.Providers), h.heartbeatCell(ref, refOK))
	}
	_ = tw.Flush()
	fmt.Fprintln(w)
	c := d.Counts
	if c == nil {
		c = &fleetCounts{}
	}
	tw = table(w)
	row(tw, "HOSTS", "FRESH", "STALE", "NEVER", "SESSIONS", "SESS-STALE", "PL-ACTIVE", "PL-QUEUED", "PL-STOPPING")
	row(tw, qi(c.Hosts), qi(c.Fresh), qi(c.Stale), qi(c.Never), qi(c.Sessions), qi(c.SessionsStale),
		qi(c.PlacementsActive), qi(c.PlacementsQueued), qi(c.PlacementsStopping))
	_ = tw.Flush()
	if d.PlacementsTruncated {
		fmt.Fprintln(w, "placement counts are a lower bound (the read hit its bound)")
	}
	fmt.Fprintln(w, storeBackupLine(d.StoreBackup))
	fmt.Fprintln(w, "halt: "+haltLine(halt, haltErr))
	pick := unknown
	switch s := strings.TrimSpace(string(d.AdvisePick)); s {
	case "":
	case "null":
		pick = "none (no eligible host)"
	default:
		var p string
		if json.Unmarshal(d.AdvisePick, &p) == nil && p != "" {
			pick = clean(p)
		}
	}
	fmt.Fprintln(w, "advise pick: "+pick)
	hasComputeUnit := false
	for _, h := range d.Hosts {
		if h.ComputeUnit != nil {
			hasComputeUnit = true
			break
		}
	}
	if hasComputeUnit {
		fmt.Fprintln(w)
		tw = table(w)
		row(tw, "UNIT-HOST", "COMPUTE-TIER", "KVM", "CGROUP-IO", "ADOT")
		for _, h := range d.Hosts {
			if h.ComputeUnit == nil {
				row(tw, qs(h.Hid), unknown, unknown, unknown, unknown)
				continue
			}
			cu := h.ComputeUnit
			row(tw, qs(h.Hid), qs(cu.ComputeUnitTier), qb(cu.KVMAvailable), qb(cu.CgroupIODelegated), qb(cu.ADOTCollectorActive))
		}
		_ = tw.Flush()
	}
}

func haltLine(h *haltDoc, errText string) string {
	if h == nil {
		return "? (" + qs(errText) + ")"
	}
	var parts []string
	switch {
	case h.Halted == nil:
		parts = append(parts, unknown)
	case *h.Halted:
		s := "HALTED: " + qs(h.Reason)
		if h.RemainingS != nil {
			s += ", " + (time.Duration(*h.RemainingS) * time.Second).String() + " left"
		}
		parts = append(parts, s)
	default:
		parts = append(parts, "clear")
	}
	if h.FleetSteer != nil && h.FleetSteer.State != "clear" {
		s := "fleet-steer file " + qs(h.FleetSteer.State)
		if h.FleetSteer.Reason != "" {
			s += ": " + qs(h.FleetSteer.Reason)
		}
		parts = append(parts, s)
	}
	if h.PlacementsRefused != nil && *h.PlacementsRefused {
		parts = append(parts, "new placements refused")
	}
	return strings.Join(parts, "; ")
}

func cmdFleet(c *cli, args []string) error {
	fs := newFlagSet("fleet", c.stderr)
	c.globalFlags(fs)
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("fleet takes no arguments")
	}
	r, err := c.get("/v1/fleet", nil)
	if err != nil {
		return err
	}
	if c.emitJSON(r) {
		return nil
	}
	var d fleetDoc
	if err := r.decode(&d); err != nil {
		return err
	}
	var halt *haltDoc
	haltErr := ""
	hr, herr := c.get("/v1/halt", nil)
	if herr == nil {
		var h haltDoc
		if derr := hr.decode(&h); derr == nil {
			halt = &h
		} else {
			haltErr = derr.Error()
		}
	} else {
		haltErr = herr.Error()
	}
	renderFleet(c.stdout, d, halt, haltErr)
	return nil
}

func cmdHealthz(c *cli, args []string) error {
	fs := newFlagSet("healthz", c.stderr)
	c.globalFlags(fs)
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("healthz takes no arguments")
	}
	var r *reply
	if c.grpc {
		r, err = c.grpcHealthz()
	} else {
		r, err = c.get("/v1/healthz", nil)
	}
	if err != nil {
		return err
	}
	if c.emitJSON(r) {
		return nil
	}
	var d struct {
		Ok  bool   `json:"ok"`
		Now string `json:"now"`
	}
	if err := r.decode(&d); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "healthz: ok=%v (now %s)\n", d.Ok, qs(d.Now))
	return nil
}

func cmdHosts(c *cli, args []string) error {
	fs := newFlagSet("hosts", c.stderr)
	c.globalFlags(fs)
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("hosts takes no arguments")
	}
	var r *reply
	if c.grpc {
		r, err = c.grpcListHosts()
	} else {
		r, err = c.get("/v1/hosts", nil)
	}
	if err != nil {
		return err
	}
	if c.emitJSON(r) {
		return nil
	}
	var d struct {
		GeneratedAt string `json:"generated_at"`
		Hosts       []struct {
			Hid         string `json:"hid"`
			State       string `json:"state"`
			Liveness    string `json:"liveness"`
			Excluded    bool   `json:"excluded"`
			HeartbeatAt string `json:"heartbeat_at"`
		} `json:"hosts"`
	}
	if err := r.decode(&d); err != nil {
		return err
	}
	ref, refOK := parseTS(d.GeneratedAt)
	tw := table(c.stdout)
	row(tw, "HOST", "STATE", "LIVENESS", "HEARTBEAT")
	for _, h := range d.Hosts {
		state := qs(h.State)
		if h.Excluded {
			state += " (excluded)"
		}
		hb := "never"
		if h.HeartbeatAt != "" {
			t, ok := parseTS(h.HeartbeatAt)
			hb = age(t, ref, ok && refOK)
		}
		row(tw, qs(h.Hid), state, qs(h.Liveness), hb)
	}
	return tw.Flush()
}

// ---- sessions ----

type sessionRow struct {
	Hid       string  `json:"hid"`
	SessionID string  `json:"session_id"`
	Name      string  `json:"name"`
	Tool      string  `json:"tool"`
	Cwd       string  `json:"cwd"`
	Stale     bool    `json:"stale"`
	Observed  string  `json:"observed_at"`
	Attach    *string `json:"attach"`
}

type sessionsDoc struct {
	GeneratedAt string `json:"generated_at"`
	Hosts       []struct {
		Hid   string `json:"hid"`
		Stale bool   `json:"stale"`
	} `json:"hosts"`
	Sessions []sessionRow `json:"sessions"`
}

// resolveHost turns a host name or hid into the canonical hid through GET
// /v1/resolve. none and ambiguous are exit 1: the controller never picks.
func (c *cli) resolveHost(name string) (string, error) {
	r, err := c.get("/v1/resolve", url.Values{"name": {name}})
	if err != nil {
		return "", err
	}
	var d resolveDoc
	if err := r.decode(&d); err != nil {
		return "", err
	}
	switch d.Match {
	case "one":
		if d.Host != nil && d.Host.Hid != "" {
			return d.Host.Hid, nil
		}
		return "", &exitErr{code: exitUnknown, msg: "fcp: UNKNOWN: resolve answered one but named no host"}
	case "ambiguous":
		return "", &exitErr{code: exitHTTP, msg: fmt.Sprintf("fcp: %q is ambiguous: %s", name, strings.Join(d.Candidates, ", "))}
	case "none":
		return "", &exitErr{code: exitHTTP, msg: fmt.Sprintf("fcp: no fleet host matches %q", name)}
	}
	return "", &exitErr{code: exitUnknown, msg: "fcp: UNKNOWN: resolve answered an unknown match value"}
}

func cmdSessions(c *cli, args []string) error {
	fs := newFlagSet("sessions", c.stderr)
	c.globalFlags(fs)
	host := fs.String("host", "", "only this host (name or hid)")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("sessions takes no arguments")
	}
	q := url.Values{}
	if *host != "" {
		hid, err := c.resolveHost(*host)
		if err != nil {
			return err
		}
		q.Set("hid", hid)
	}
	r, err := c.get("/v1/sessions", q)
	if err != nil {
		return err
	}
	if c.emitJSON(r) {
		return nil
	}
	var d sessionsDoc
	if err := r.decode(&d); err != nil {
		return err
	}
	ref, refOK := parseTS(d.GeneratedAt)
	local := c.readAutonext()
	tw := table(c.stdout)
	row(tw, "HOST", "SESSION", "TOOL", "CWD", "AGE", "ATTACH", "AUTONEXT (this host only)")
	for _, s := range d.Sessions {
		t, ok := parseTS(s.Observed)
		a := age(t, ref, ok && refOK)
		if s.Stale {
			a += " (stale)"
		}
		name := s.Name
		if name == "" {
			name = s.SessionID
		}
		attach := "-"
		if s.Attach != nil {
			attach = *s.Attach
		}
		an := ""
		if lr, ok := local.byID[s.SessionID]; ok && s.SessionID != "" {
			an = lr.Health
		}
		row(tw, qs(s.Hid), qs(name), qs(s.Tool), qs(trunc(s.Cwd, 40)), a, attach, an)
	}
	_ = tw.Flush()
	var noList []string
	for _, h := range d.Hosts {
		if h.Stale {
			noList = append(noList, h.Hid)
		}
	}
	if len(noList) > 0 {
		fmt.Fprintln(c.stdout, "no live session list (not the same as no sessions): "+clean(strings.Join(noList, ", ")))
	}
	return nil
}

// ---- advise ----

type adviseDoc struct {
	Limits struct {
		Provider string `json:"provider"`
	} `json:"limits"`
	Pick *string `json:"pick"`
	Rows []struct {
		Hid     string   `json:"hid"`
		Verdict string   `json:"verdict"`
		Reasons []string `json:"reasons"`
		Load    *struct {
			PerCPU *float64 `json:"per_cpu"`
		} `json:"load"`
		Providers map[string]provV `json:"providers"`
	} `json:"rows"`
}

func cmdAdvise(c *cli, args []string) error {
	fs := newFlagSet("advise", c.stderr)
	c.globalFlags(fs)
	provider := fs.String("provider", "", "claude or codex: a host walled for it is ineligible")
	maxLoad := fs.String("max-load-per-cpu", "", "load per cpu limit")
	maxPSI := fs.String("max-cpu-some-avg60", "", "cpu pressure avg60 limit")
	maxSess := fs.String("max-sessions", "", "live session limit")
	verified := fs.Bool("verified", false, "require a verified host")
	preferKnown := fs.Bool("prefer-known", false, "with --provider: rank hosts whose provider state is ok before unknown")
	margin := fs.String("margin", "", "hysteresis margin 0..1")
	minStable := fs.String("min-stable-s", "", "seconds a host must have been quiet")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("advise takes no arguments (the controller has no classes parameter; use run --dry-run to test classes)")
	}
	q := url.Values{}
	set := func(k, v string) {
		if v != "" {
			q.Set(k, v)
		}
	}
	set("provider", *provider)
	set("max_load_per_cpu", *maxLoad)
	set("max_cpu_some_avg60", *maxPSI)
	set("max_sessions", *maxSess)
	set("margin", *margin)
	set("min_stable_s", *minStable)
	if *verified {
		q.Set("verified", "1")
	}
	if *preferKnown {
		q.Set("prefer_known", "1")
	}
	r, err := c.get("/v1/advise", q)
	if err != nil {
		return err
	}
	if c.emitJSON(r) {
		return nil
	}
	var d adviseDoc
	if err := r.decode(&d); err != nil {
		return err
	}
	pick := "none (no eligible host)"
	if d.Pick != nil {
		pick = clean(*d.Pick)
	}
	fmt.Fprintln(c.stdout, "pick: "+pick)
	tw := table(c.stdout)
	hdr := []string{"HOST", "VERDICT", "LOAD/CPU"}
	if d.Limits.Provider != "" {
		hdr = append(hdr, strings.ToUpper(d.Limits.Provider))
	}
	row(tw, append(hdr, "REASONS")...)
	for _, r := range d.Rows {
		per := unknown
		if r.Load != nil {
			per = qf(r.Load.PerCPU, 2)
		}
		cells := []string{qs(r.Hid), qs(r.Verdict), per}
		if d.Limits.Provider != "" {
			cells = append(cells, qs(r.Providers[d.Limits.Provider].State))
		}
		reasons := "-"
		if len(r.Reasons) > 0 {
			reasons = strings.Join(r.Reasons, "; ")
		}
		row(tw, append(cells, reasons)...)
	}
	return tw.Flush()
}

// ---- resolve ----

type resolveDoc struct {
	Name      string  `json:"name"`
	Match     string  `json:"match"`
	MatchedOn *string `json:"matched_on"`
	Host      *struct {
		Hid          string `json:"hid"`
		RegistryName string `json:"registry_name"`
		SSHAlias     string `json:"ssh_alias"`
		State        string `json:"state"`
		TailnetIP    string `json:"tailnet_ip"`
	} `json:"host"`
	Candidates []string `json:"candidates"`
}

func cmdResolve(c *cli, args []string) error {
	fs := newFlagSet("resolve", c.stderr)
	c.globalFlags(fs)
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageErr("usage: fcp resolve NAME")
	}
	r, err := c.get("/v1/resolve", url.Values{"name": {pos[0]}})
	if err != nil {
		return err
	}
	if c.emitJSON(r) {
		return nil
	}
	var d resolveDoc
	if err := r.decode(&d); err != nil {
		return err
	}
	w := c.stdout
	fmt.Fprintln(w, "name:       "+qs(d.Name))
	fmt.Fprintln(w, "match:      "+qs(d.Match))
	if d.MatchedOn != nil {
		fmt.Fprintln(w, "matched on: "+qs(*d.MatchedOn))
	}
	if d.Host != nil {
		fmt.Fprintln(w, "hid:        "+qs(d.Host.Hid))
		fmt.Fprintln(w, "registry:   "+qs(d.Host.RegistryName))
		fmt.Fprintln(w, "ssh alias:  "+qs(d.Host.SSHAlias))
		fmt.Fprintln(w, "state:      "+qs(d.Host.State))
		fmt.Fprintln(w, "tailnet ip: "+qs(d.Host.TailnetIP))
	}
	if len(d.Candidates) > 0 {
		fmt.Fprintln(w, "candidates: "+clean(strings.Join(d.Candidates, ", ")))
	}
	if d.Match != "one" {
		// Scripts branch on the exit status: only a single match is a success.
		return &exitErr{code: exitHTTP, msg: "fcp: resolve " + clean(pos[0]) + ": match " + qs(d.Match)}
	}
	return nil
}
