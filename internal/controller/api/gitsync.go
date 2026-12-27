package api

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// GitSyncReader is implemented by a store that keeps the per-host gitsync.*
// probe facts. It returns the facts as the agent
// sent them and when the controller received them; found is false when the host
// never reported them or its latest report carried none. The view below parses
// and validates the text on every read: it is remote input.
type GitSyncReader interface {
	GitSyncFacts(ctx context.Context, hid string) (facts map[string]string, receivedAt time.Time, found bool, err error)
}

// gitSyncFreshFor is how long a gitsync reading counts: three probe cycles, the
// same limit as hotproc and the host labels. Older, the block says stale: true.
const gitSyncFreshFor = model.LabelsFreshFor

// gitSyncCheckoutStaleAfter is how long origin/main may sit unchanged on a
// checkout that is not current before that checkout is flagged stale (2 h).
const gitSyncCheckoutStaleAfter = 2 * time.Hour

// gitsync block states; absent means no gitsync.state was reported (an agent
// that is not sampling), never "all checkouts current".
const (
	gitSyncAbsent   = "absent"
	gitSyncObserved = "observed"
	gitSyncError    = "error"
)

// Per-checkout sync verdicts (gitSyncCheckoutView.Sync).
const (
	SyncCurrent = "current"
	SyncBehind  = "behind"
	// SyncRemoteAhead: HEAD equals the local origin/main ref (behind 0), but
	// the bounded ls-remote saw a different remote main: origin moved and this
	// checkout has not fetched it yet, so how far behind is unknown.
	SyncRemoteAhead = "remote-ahead"
	SyncFetchFailed = "fetch-failed"
	SyncUnknown     = "unknown"
)

const maxGitSyncCheckouts = 10

var (
	gitSyncWordRE   = regexp.MustCompile(`^[A-Za-z0-9._:/@+\\-]{1,200}$`)
	gitSyncSHARE    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	gitSyncReasonRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)
	gitSyncKeys     = []string{
		"name", "state", "reason", "head", "origin_main", "behind", "ahead", "branch", "dirty",
		"origin_main_age_s", "observed_at", "fetch", "remote_main", "fetch_timeout_s", "fetch_elapsed_ms", "fetch_at",
	}
)

// gitSyncFetchView is the checkout's bounded ls-remote. timeout_s and
// elapsed_ms sit beside the verdict so a fetch-auth-hang at 15 s is
// distinguishable from a slow link.
type gitSyncFetchView struct {
	Verdict    string     `json:"verdict"`
	RemoteMain *string    `json:"remote_main"`
	Reason     string     `json:"reason,omitempty"`
	TimeoutS   *int       `json:"timeout_s"`
	ElapsedMS  *int64     `json:"elapsed_ms"`
	ObservedAt *time.Time `json:"observed_at"`
}

// gitSyncCheckoutView is one checkout. Every value the host could not read is
// null, never 0 or "": unknown is not zero, not ok and not LANDED.
type gitSyncCheckoutView struct {
	Name           string           `json:"name"`
	State          string           `json:"state"` // ok | absent | error
	Reason         string           `json:"reason,omitempty"`
	Head           *string          `json:"head"`
	OriginMain     *string          `json:"origin_main"`
	Behind         *int             `json:"behind"`
	Ahead          *int             `json:"ahead"`
	Branch         *string          `json:"branch"`
	Dirty          *int             `json:"dirty"`
	OriginMainAgeS *int64           `json:"origin_main_age_s"`
	ObservedAt     *time.Time       `json:"observed_at"`
	FetchProbe     gitSyncFetchView `json:"fetch_probe"`
	Sync           string           `json:"sync"`
	Stale          bool             `json:"stale"`
}

// gitSyncView is the host's git-sync report. checkouts is null unless state is
// observed; checkouts_unparsed counts rows the host sent that failed
// validation (they are never dropped silently).
type gitSyncView struct {
	State             string                `json:"state"`
	Reason            string                `json:"reason,omitempty"`
	ObservedAt        *time.Time            `json:"observed_at"`
	Stale             bool                  `json:"stale"`
	AgentBuild        *string               `json:"agent_build"`
	Checkouts         []gitSyncCheckoutView `json:"checkouts"`
	CheckoutsUnparsed int                   `json:"checkouts_unparsed,omitempty"`
	CheckoutsDropped  int                   `json:"checkouts_dropped,omitempty"`
}

func gitSyncNull(v string) bool { return v == "-" || v == "" }

func gitSyncStrPtr(v string) *string {
	if gitSyncNull(v) {
		return nil
	}
	return &v
}

func gitSyncSHAPtr(v string) *string {
	if gitSyncSHARE.MatchString(v) {
		return &v
	}
	return nil
}

func gitSyncIntPtr(v string, max int64) (*int, bool) {
	if gitSyncNull(v) {
		return nil, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || int64(n) > max || v != strconv.Itoa(n) {
		return nil, false
	}
	return &n, true
}

func gitSyncTimePtr(v string) (*time.Time, bool) {
	if gitSyncNull(v) {
		return nil, true
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, false
	}
	t = t.UTC()
	return &t, true
}

// parseGitSyncCheckout validates one gitsync.checkout.<i> value. All sixteen
// keys must appear once; unknown extra keys are ignored.
func parseGitSyncCheckout(raw string) (gitSyncCheckoutView, bool) {
	var c gitSyncCheckoutView
	kv := map[string]string{}
	for _, w := range strings.Fields(raw) {
		k, v, ok := strings.Cut(w, "=")
		if !ok || k == "" || !gitSyncWordRE.MatchString(v) {
			return c, false
		}
		if _, dup := kv[k]; dup {
			return c, false
		}
		kv[k] = v
	}
	for _, k := range gitSyncKeys {
		if _, ok := kv[k]; !ok {
			return c, false
		}
	}
	if gitSyncNull(kv["name"]) {
		return c, false
	}
	c.Name = kv["name"]
	switch kv["state"] {
	case "ok", "absent", "error":
		c.State = kv["state"]
	default:
		return c, false
	}
	reason := ""
	if r := kv["reason"]; !gitSyncNull(r) && gitSyncReasonRE.MatchString(r) {
		reason = r
	}
	const big = 1 << 40
	var ok1, ok2, ok3, ok4, ok5, ok6, ok7, ok8 bool
	c.Head, c.OriginMain = gitSyncSHAPtr(kv["head"]), gitSyncSHAPtr(kv["origin_main"])
	c.Behind, ok1 = gitSyncIntPtr(kv["behind"], 10_000_000)
	c.Ahead, ok2 = gitSyncIntPtr(kv["ahead"], 10_000_000)
	c.Dirty, ok3 = gitSyncIntPtr(kv["dirty"], 10_000_000)
	c.Branch = gitSyncStrPtr(kv["branch"])
	if age, ok := gitSyncIntPtr(kv["origin_main_age_s"], big); ok && age != nil {
		a := int64(*age)
		c.OriginMainAgeS = &a
		ok4 = true
	} else {
		ok4 = ok
	}
	c.ObservedAt, ok5 = gitSyncTimePtr(kv["observed_at"])
	f := &c.FetchProbe
	// On an ok row the agent puts the ls-remote reason in reason; on an absent
	// or error row it is why the checkout could not be read.
	if c.State == "ok" {
		f.Reason = reason
	} else {
		c.Reason = reason
	}
	f.Verdict = kv["fetch"]
	f.RemoteMain = gitSyncSHAPtr(kv["remote_main"])
	f.TimeoutS, ok6 = gitSyncIntPtr(kv["fetch_timeout_s"], 3600)
	if el, ok := gitSyncIntPtr(kv["fetch_elapsed_ms"], big); ok && el != nil {
		e := int64(*el)
		f.ElapsedMS = &e
		ok7 = true
	} else {
		ok7 = ok
	}
	f.ObservedAt, ok8 = gitSyncTimePtr(kv["fetch_at"])
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7 && ok8) {
		return c, false
	}
	if c.State == "ok" && gitSyncNull(f.Verdict) {
		return c, false
	}
	if gitSyncNull(f.Verdict) {
		f.Verdict = "unknown"
	}
	return c, true
}

// gitSyncDerive sets sync and stale. fetch-failed outranks behind: a checkout
// that cannot reach origin is behind by an unknown amount, and the fault to
// fix is the fetch; the local behind count stays in the row.
func gitSyncDerive(c *gitSyncCheckoutView) {
	switch {
	case c.State != "ok":
		c.Sync = SyncUnknown
	default:
		switch c.FetchProbe.Verdict {
		case "ok":
			switch {
			case c.Behind == nil || c.OriginMain == nil || c.FetchProbe.RemoteMain == nil:
				c.Sync = SyncUnknown
			case *c.Behind > 0:
				c.Sync = SyncBehind
			case *c.FetchProbe.RemoteMain != *c.OriginMain:
				c.Sync = SyncRemoteAhead
			default:
				c.Sync = SyncCurrent
			}
		case "fetch-auth-hang", "fetch-auth-failed", "network-down", "error":
			c.Sync = SyncFetchFailed
		default: // pending or a verdict this controller does not know
			c.Sync = SyncUnknown
		}
	}
	c.Stale = c.Sync != SyncCurrent && c.OriginMainAgeS != nil && *c.OriginMainAgeS > int64(gitSyncCheckoutStaleAfter/time.Second)
}

// gitSyncOf renders the stored facts. Always non-nil: a host that never
// reported one is absent, not missing.
func gitSyncOf(facts map[string]string, receivedAt time.Time, found bool, now time.Time) *gitSyncView {
	if !found || facts == nil {
		return &gitSyncView{State: gitSyncAbsent, Reason: "no_gitsync_state"}
	}
	at := receivedAt.UTC()
	v := &gitSyncView{ObservedAt: &at, Stale: now.Sub(receivedAt) > gitSyncFreshFor}
	if b := facts["gitsync.agent_build"]; gitSyncWordRE.MatchString(b) {
		v.AgentBuild = &b
	}
	switch facts["gitsync.state"] {
	case gitSyncError:
		v.State, v.Reason = gitSyncError, "unspecified"
		if r := facts["gitsync.reason"]; r != "" {
			v.Reason = "invalid_reason"
			if gitSyncReasonRE.MatchString(r) {
				v.Reason = r
			}
		}
		return v
	case gitSyncObserved:
	default:
		v.State, v.Reason = gitSyncError, "invalid_state"
		return v
	}
	v.State = gitSyncObserved
	v.Checkouts = []gitSyncCheckoutView{}
	for i := 0; i < maxGitSyncCheckouts; i++ {
		raw, ok := facts["gitsync.checkout."+strconv.Itoa(i)]
		if !ok {
			continue
		}
		c, ok := parseGitSyncCheckout(raw)
		if !ok {
			v.CheckoutsUnparsed++
			continue
		}
		gitSyncDerive(&c)
		v.Checkouts = append(v.Checkouts, c)
	}
	if n, err := strconv.Atoi(facts["gitsync.dropped"]); err == nil && n > 0 && n < 1_000_000 {
		v.CheckoutsDropped = n
	}
	if len(v.Checkouts)+v.CheckoutsUnparsed == 0 {
		// Observed with nothing to read is not "everything is current".
		v.State, v.Reason, v.Checkouts = gitSyncError, "no_checkouts", nil
	}
	return v
}

// gitSyncFor reads one host's stored gitsync facts and renders them; nil when
// the store keeps none at all (then nothing is known, not even absent).
func (s *Server) gitSyncFor(ctx context.Context, hid string, now time.Time) (*gitSyncView, error) {
	r, ok := s.Store.(GitSyncReader)
	if !ok {
		return nil, nil
	}
	facts, at, found, err := r.GitSyncFacts(ctx, hid)
	if err != nil {
		return nil, err
	}
	return gitSyncOf(facts, at, found, now), nil
}
