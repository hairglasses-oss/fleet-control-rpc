package api

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CodexWallReader is implemented by a store that keeps the per-host codexwall.*
// probe facts. It returns the facts as the agent sent
// them and when the controller received them; found is false when the host never
// reported them or its latest report carried none. The view below parses and
// validates the text on every read: it is remote input.
type CodexWallReader interface {
	CodexWallFacts(ctx context.Context, hid string) (facts map[string]string, receivedAt time.Time, found bool, err error)
}

// CodexWallApplier is the write half: handlePutHost calls it right after
// ApplyHostReport so the facts a report carries reach the store.
type CodexWallApplier interface {
	ApplyCodexWall(ctx context.Context, hid string, facts map[string]string, now time.Time) error
}

// codexWallInReport is implemented by a store whose ApplyHostReport already
// stores the codexwall.* facts in the report transaction (store.Store): one
// write, and a failure there fails the report, never half of it.
type codexWallInReport interface{ CodexWallInReport() }

// SchemaCodexWalls is the GET /v1/codex/walls document schema.
const SchemaCodexWalls = "fleet.codex-walls.v1"

const (
	// codexWallCadence is the agent's scan cadence (internal/probe/codexwall.go);
	// a reading older than three of them is stale.
	codexWallCadence  = 5 * time.Minute
	codexWallFreshFor = 3 * codexWallCadence
	// codexWallReceiveFreshFor: the facts row is rewritten by every report, so one
	// the controller has not received for this long means the agent stopped.
	codexWallReceiveFreshFor = gitSyncFreshFor

	maxCodexWallRows = 40

	codexWallAbsent   = "absent"
	codexWallObserved = "observed"
	codexWallError    = "error"

	// Thread states.
	CodexWallStopped = "stopped_at_wall"
	CodexWallOpen    = "walled_open"
	CodexWallPassed  = "wall_passed"
)

var (
	codexWallWordRE   = regexp.MustCompile(`^[A-Za-z0-9._:/@+~\\-]{1,200}$`)
	codexWallReasonRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)
	codexWallKeys     = []string{"thread", "home", "cwd", "parent", "state", "wall_at", "resets_at", "last_row_at", "life", "pct"}
)

// codexWallThreadView is one thread. A value the host could not read is null.
type codexWallThreadView struct {
	Thread    string     `json:"thread"`
	Home      string     `json:"home"`
	Cwd       *string    `json:"cwd"`
	Parent    *string    `json:"parent"`
	State     string     `json:"state"` // stopped_at_wall | walled_open | wall_passed
	WallAt    time.Time  `json:"wall_at"`
	ResetsAt  *time.Time `json:"resets_at"`
	LastRowAt *time.Time `json:"last_row_at"`
	Life      string     `json:"life"` // started | complete | aborted | unknown
	Pct       *float64   `json:"pct"`
}

type codexWallCounts struct {
	StoppedAtWall int `json:"stopped_at_wall"`
	WalledOpen    int `json:"walled_open"`
	WallPassed    int `json:"wall_passed"`
}

// codexWallView is the host's Codex wall report. counts is null when the host
// did not send a valid counts fact (unknown, never 0); threads is null unless the
// host reported rows; bad_rows counts rows that failed validation.
type codexWallView struct {
	State           string                `json:"state"`
	Reason          string                `json:"reason,omitempty"`
	ObservedAt      *time.Time            `json:"observed_at"`
	Stale           bool                  `json:"stale"`
	WindowH         *int                  `json:"window_h"`
	Scanned         *int                  `json:"scanned"`
	Unreadable      *int                  `json:"unreadable"`
	SkippedImported *int                  `json:"skipped_imported"`
	FilesCapped     int                   `json:"files_capped,omitempty"`
	AgentBuild      *string               `json:"agent_build"`
	Counts          *codexWallCounts      `json:"counts"`
	Truncated       int                   `json:"truncated"`
	BadRows         int                   `json:"bad_rows"`
	Threads         []codexWallThreadView `json:"threads"`
}

func codexWallNull(v string) bool { return v == "-" || v == "" }

func codexWallTimePtr(v string) (*time.Time, bool) {
	if codexWallNull(v) {
		return nil, true
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, false
	}
	t = t.UTC()
	return &t, true
}

// parseCodexWallThread validates one codexwall.t.<n> value. All ten keys must
// appear once; unknown extra keys are ignored.
func parseCodexWallThread(raw string) (codexWallThreadView, bool) {
	var c codexWallThreadView
	kv := map[string]string{}
	for _, w := range strings.Fields(raw) {
		k, v, ok := strings.Cut(w, "=")
		if !ok || k == "" || !codexWallWordRE.MatchString(v) {
			return c, false
		}
		if _, dup := kv[k]; dup {
			return c, false
		}
		kv[k] = v
	}
	for _, k := range codexWallKeys {
		if _, ok := kv[k]; !ok {
			return c, false
		}
	}
	if codexWallNull(kv["thread"]) || codexWallNull(kv["home"]) {
		return c, false
	}
	c.Thread, c.Home = kv["thread"], kv["home"]
	if !codexWallNull(kv["cwd"]) {
		v := kv["cwd"]
		c.Cwd = &v
	}
	if !codexWallNull(kv["parent"]) {
		v := kv["parent"]
		c.Parent = &v
	}
	switch kv["state"] {
	case CodexWallStopped, CodexWallOpen, CodexWallPassed:
		c.State = kv["state"]
	default:
		return c, false
	}
	switch kv["life"] {
	case "started", "complete", "aborted", "unknown":
		c.Life = kv["life"]
	default:
		return c, false
	}
	wall, ok := codexWallTimePtr(kv["wall_at"])
	if !ok || wall == nil {
		return c, false // a thread with no wall time is not a wall row
	}
	c.WallAt = *wall
	var ok1, ok2 bool
	c.ResetsAt, ok1 = codexWallTimePtr(kv["resets_at"])
	c.LastRowAt, ok2 = codexWallTimePtr(kv["last_row_at"])
	if !ok1 || !ok2 {
		return c, false
	}
	if !codexWallNull(kv["pct"]) {
		p, err := strconv.ParseFloat(kv["pct"], 64)
		// NaN and Inf parse without error, and json.Marshal of a NaN fails,
		// which would turn /v1/hosts and /v1/fleet into a 500 for every host.
		if err != nil || math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > 1000 {
			return c, false
		}
		c.Pct = &p
	}
	return c, true
}

func codexWallIntPtr(v string, max int) *int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > max || v != strconv.Itoa(n) {
		return nil
	}
	return &n
}

// parseCodexWallCounts reads "stopped_at_wall=N walled_open=N wall_passed=N".
func parseCodexWallCounts(v string) *codexWallCounts {
	kv := map[string]int{}
	for _, w := range strings.Fields(v) {
		k, s, ok := strings.Cut(w, "=")
		if !ok {
			return nil
		}
		n := codexWallIntPtr(s, 10_000_000)
		if n == nil {
			return nil
		}
		if _, dup := kv[k]; dup {
			return nil
		}
		kv[k] = *n
	}
	a, ok1 := kv[CodexWallStopped]
	b, ok2 := kv[CodexWallOpen]
	c, ok3 := kv[CodexWallPassed]
	if !ok1 || !ok2 || !ok3 || len(kv) != 3 {
		return nil
	}
	return &codexWallCounts{StoppedAtWall: a, WalledOpen: b, WallPassed: c}
}

func codexWallRank(s string) int {
	switch s {
	case CodexWallStopped:
		return 0
	case CodexWallOpen:
		return 1
	}
	return 2
}

// codexWallOf renders the stored facts. Always non-nil: a host that never
// reported one is absent, not missing.
func codexWallOf(facts map[string]string, receivedAt time.Time, found bool, now time.Time) *codexWallView {
	if !found || facts == nil {
		return &codexWallView{State: codexWallAbsent, Reason: "no_codexwall_state"}
	}
	v := &codexWallView{}
	if b := facts["codexwall.agent_build"]; codexWallWordRE.MatchString(b) {
		v.AgentBuild = &b
	}
	obs, ok := codexWallTimePtr(facts["codexwall.observed_at"])
	if !ok || obs == nil {
		v.State, v.Reason, v.Stale = codexWallError, "invalid_observed_at", true
		return v
	}
	v.ObservedAt = obs
	v.Stale = now.Sub(*obs) > codexWallFreshFor || now.Sub(receivedAt) > codexWallReceiveFreshFor
	switch facts["codexwall.state"] {
	case codexWallError:
		v.State, v.Reason = codexWallError, "unspecified"
		if r := facts["codexwall.reason"]; r != "" {
			v.Reason = "invalid_reason"
			if codexWallReasonRE.MatchString(r) {
				v.Reason = r
			}
		}
	case codexWallObserved:
		v.State = codexWallObserved
	default:
		v.State, v.Reason = codexWallError, "invalid_state"
		return v
	}
	v.WindowH = codexWallIntPtr(facts["codexwall.window_h"], 24*365)
	v.Scanned = codexWallIntPtr(facts["codexwall.scanned"], 10_000_000)
	v.Unreadable = codexWallIntPtr(facts["codexwall.unreadable"], 10_000_000)
	v.SkippedImported = codexWallIntPtr(facts["codexwall.skipped_imported"], 10_000_000)
	if n := codexWallIntPtr(facts["codexwall.files_capped"], 10_000_000); n != nil {
		v.FilesCapped = *n
	}
	v.Counts = parseCodexWallCounts(facts["codexwall.counts"])
	if n := codexWallIntPtr(facts["codexwall.truncated"], 10_000_000); n != nil {
		v.Truncated = *n
	}
	for i := 0; i < maxCodexWallRows; i++ {
		raw, ok := facts["codexwall.t."+strconv.Itoa(i)]
		if !ok {
			continue
		}
		c, ok := parseCodexWallThread(raw)
		if !ok {
			v.BadRows++
			continue
		}
		v.Threads = append(v.Threads, c)
	}
	if v.State == codexWallObserved && v.Counts == nil {
		// Observed with no usable counts is not "zero walled threads".
		v.State, v.Reason = codexWallError, "invalid_counts"
	}
	return v
}

// codexWallFor reads one host's stored codexwall facts and renders them; nil when
// the store keeps none at all (then nothing is known, not even absent).
func (s *Server) codexWallFor(ctx context.Context, hid string, now time.Time) (*codexWallView, error) {
	r, ok := s.Store.(CodexWallReader)
	if !ok {
		return nil, nil
	}
	facts, at, found, err := r.CodexWallFacts(ctx, hid)
	if err != nil {
		return nil, err
	}
	return codexWallOf(facts, at, found, now), nil
}

type codexWallsHost struct {
	Hid       string `json:"hid"`
	State     string `json:"state"`
	Reason    string `json:"reason,omitempty"`
	Stale     bool   `json:"stale"`
	Truncated int    `json:"truncated"`
	BadRows   int    `json:"bad_rows"`
	// FilesCapped counts rollouts the host's last scan did not read (per-scan
	// cap or deadline): the thread list for that host is then incomplete.
	FilesCapped int              `json:"files_capped"`
	Unread      *int             `json:"unreadable"`
	Scanned     *int             `json:"scanned"`
	Counts      *codexWallCounts `json:"counts"`
}

type codexWallsThread struct {
	Hid      string     `json:"hid"`
	Home     string     `json:"home"`
	Thread   string     `json:"thread"`
	Parent   *string    `json:"parent"`
	Cwd      *string    `json:"cwd"`
	State    string     `json:"state"`
	WallAt   time.Time  `json:"wall_at"`
	ResetsAt *time.Time `json:"resets_at"`
	// ResetsFrom says where resets_at came from: "thread" (this thread's own
	// wall row), "home" (its wall row carried no limit window, so the reset is
	// the one a walled sibling thread on the same host and Codex home reports),
	// or "none".
	ResetsFrom  string     `json:"resets_from"`
	LastRowAt   *time.Time `json:"last_row_at"`
	LastRowAgeS *int64     `json:"last_row_age_s"`
	// Stale is true when the host's reading is stale: the thread may have been
	// resumed since.
	Stale bool `json:"stale"`
}

// codexWallsGap names one reporting host whose thread list is not complete.
type codexWallsGap struct {
	Hid    string `json:"hid"`
	Reason string `json:"reason"`
}

type codexWallsDoc struct {
	Schema      string    `json:"schema"`
	GeneratedAt time.Time `json:"generated_at"`
	// Complete is true only when at least one host reports and every host that
	// ever heartbeated has a fresh heartbeat and a fresh observed codexwall
	// reading with nothing capped, truncated, unparsed or unreadable: then the
	// threads list is the whole takeover set for those hosts. Incomplete names
	// each host that fails and why; NotReporting lists hosts that never
	// heartbeated (not counted against Complete, never assumed wall-free).
	Complete     bool               `json:"complete"`
	Incomplete   []codexWallsGap    `json:"incomplete"`
	NotReporting []string           `json:"not_reporting"`
	Hosts        []codexWallsHost   `json:"hosts"`
	Threads      []codexWallsThread `json:"threads"`
	Note         string             `json:"note"`
}

const codexWallsNote = "the takeover list: threads that stopped at a Codex usage wall, stopped_at_wall first; " +
	"a host with state absent or error, or stale true, is not known to have no walled threads; " +
	"counts is null when the host sent no valid counts; threads per host are capped (truncated rows are counted, not listed)"

// handleCodexWalls is GET /v1/codex/walls: every host's Codex wall block and the
// fleet-wide takeover list. It reads only.
func (s *Server) handleCodexWalls(w http.ResponseWriter, r *http.Request) {
	if bad := unknownParam(r); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	if _, ok := s.Store.(CodexWallReader); !ok {
		writeErr(w, http.StatusNotImplemented, "this store keeps no Codex wall facts")
		return
	}
	ctx := r.Context()
	now := s.now()
	snaps, err := s.visibleSnapshots(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Host.Hid < snaps[j].Host.Hid })
	doc := codexWallsDoc{
		Schema: SchemaCodexWalls, GeneratedAt: now.UTC(), Incomplete: []codexWallsGap{}, NotReporting: []string{},
		Hosts: []codexWallsHost{}, Threads: []codexWallsThread{}, Note: codexWallsNote,
	}
	counted := 0
	for _, sn := range snaps {
		hid := sn.Host.Hid
		v, err := s.codexWallFor(ctx, hid, now)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		if v == nil {
			continue
		}
		doc.Hosts = append(doc.Hosts, codexWallsHost{
			Hid: hid, State: v.State, Reason: v.Reason, Stale: v.Stale, Truncated: v.Truncated, BadRows: v.BadRows, FilesCapped: v.FilesCapped,
			Unread: v.Unreadable, Scanned: v.Scanned, Counts: v.Counts,
		})
		if sn.Host.LastHeartbeat == nil {
			doc.NotReporting = append(doc.NotReporting, hid)
		} else {
			counted++
			if r := codexWallGapReason(v, freshnessOf(sn.Host.LastHeartbeat, now)); r != "" {
				doc.Incomplete = append(doc.Incomplete, codexWallsGap{Hid: hid, Reason: r})
			}
		}
		for _, t := range v.Threads {
			row := codexWallsThread{
				Hid: hid, Home: t.Home, Thread: t.Thread, Parent: t.Parent, Cwd: t.Cwd, State: t.State,
				WallAt: t.WallAt, ResetsAt: t.ResetsAt, LastRowAt: t.LastRowAt, Stale: v.Stale,
			}
			if t.LastRowAt != nil {
				a := int64(now.Sub(*t.LastRowAt) / time.Second)
				if a < 0 {
					a = 0
				}
				row.LastRowAgeS = &a
			}
			doc.Threads = append(doc.Threads, row)
		}
	}
	doc.Complete = counted > 0 && len(doc.Incomplete) == 0
	fillHomeResets(doc.Threads)
	sort.SliceStable(doc.Threads, func(i, j int) bool {
		a, b := doc.Threads[i], doc.Threads[j]
		if ra, rb := codexWallRank(a.State), codexWallRank(b.State); ra != rb {
			return ra < rb
		}
		if !a.WallAt.Equal(b.WallAt) {
			return a.WallAt.After(b.WallAt)
		}
		if a.Hid != b.Hid {
			return a.Hid < b.Hid
		}
		return a.Thread < b.Thread
	})
	writeJSON(w, http.StatusOK, doc)
}

// codexWallGapReason is why one heartbeating host's thread list is not the whole
// set, or "" when it is. The first failing check wins.
func codexWallGapReason(v *codexWallView, heartbeat string) string {
	switch {
	case heartbeat != freshFresh:
		return "heartbeat_" + strings.ToLower(heartbeat)
	case v.State == codexWallAbsent:
		return "absent:" + v.Reason
	case v.State != codexWallObserved:
		return v.State + ":" + v.Reason
	case v.Stale:
		return "stale"
	case v.FilesCapped > 0:
		return "files_capped:" + strconv.Itoa(v.FilesCapped)
	case v.Truncated > 0:
		return "truncated:" + strconv.Itoa(v.Truncated)
	case v.BadRows > 0:
		return "bad_rows:" + strconv.Itoa(v.BadRows)
	case v.Unreadable != nil && *v.Unreadable > 0:
		return "unreadable:" + strconv.Itoa(*v.Unreadable)
	}
	return ""
}

// fillHomeResets sets resets_from on every row and, for a walled thread whose
// wall row carried no limit window (a no-credits row with primary and secondary
// null), borrows resets_at from a walled sibling on the same host and Codex home:
// one account's wall resets once for every thread on it. Only a sibling reset
// later than this thread's wall counts (an earlier one is another window), and
// the sibling with the newest wall wins. A wall_passed row never borrows.
func fillHomeResets(rows []codexWallsThread) {
	for i := range rows {
		if rows[i].ResetsAt != nil {
			rows[i].ResetsFrom = "thread"
		} else {
			rows[i].ResetsFrom = "none"
		}
	}
	for i := range rows {
		t := &rows[i]
		if t.ResetsFrom != "none" || codexWallRank(t.State) > codexWallRank("walled_open") {
			continue
		}
		var best *codexWallsThread
		for j := range rows {
			s := &rows[j]
			if j == i || s.ResetsFrom != "thread" || s.Hid != t.Hid || s.Home != t.Home ||
				codexWallRank(s.State) > codexWallRank("walled_open") || !s.ResetsAt.After(t.WallAt) {
				continue
			}
			if best == nil || s.WallAt.After(best.WallAt) {
				best = s
			}
		}
		if best != nil {
			r := *best.ResetsAt
			t.ResetsAt, t.ResetsFrom = &r, "home"
		}
	}
}
