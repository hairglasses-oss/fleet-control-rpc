package api

import (
	"slices"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// reconcileVerdicts are the heartbeat outcome verdicts the per-host reconcile
// counters keep. renewed, denied, orphan, foreign and ignored come from
// Store.Renew; absent and released come from the heartbeat handler's pass over
// RenewResult.Absent. Any other verdict counts as "other", so a new verdict
// shows up instead of vanishing.
var reconcileVerdicts = accounting.HeartbeatOutcomeVerdicts

// reconcileTally is one host's counters since Since.
type reconcileTally struct {
	since  time.Time
	lastAt time.Time
	counts map[string]int64
	last   map[string]int
}

// reconcileCounters is the process-local per-host tally of heartbeat
// reconcile outcomes. It lives in memory only: a controller restart starts
// every host again from zero, and each host's since says from when.
type reconcileCounters struct {
	mu sync.Mutex
	by map[string]*reconcileTally
}

func reconcileVerdictOf(v string) string {
	if slices.Contains(reconcileVerdicts, v) {
		return v
	}
	return "other"
}

// record adds one heartbeat's outcomes for hid at now. A heartbeat with no
// outcomes still moves last_at and clears last, so last always describes the
// newest heartbeat.
func (c *reconcileCounters) record(hid string, outcomes []model.RenewOutcome, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.by == nil {
		c.by = map[string]*reconcileTally{}
	}
	t := c.by[hid]
	if t == nil {
		t = &reconcileTally{since: now.UTC(), counts: map[string]int64{}}
		c.by[hid] = t
	}
	t.lastAt = now.UTC()
	t.last = map[string]int{}
	for _, oc := range outcomes {
		v := reconcileVerdictOf(oc.Verdict)
		t.counts[v]++
		t.last[v]++
	}
}

// reconcileView is GET /v1/fleet's per-host reconcile block.
type reconcileView struct {
	// Since is when this controller process first saw a heartbeat from the
	// host; counts cover heartbeats from then on.
	Since time.Time `json:"since"`
	// LastAt is the newest heartbeat counted.
	LastAt time.Time `json:"last_at"`
	// Counts holds every verdict in reconcileVerdicts, zero included.
	Counts map[string]int64 `json:"counts"`
	// Last is the newest heartbeat's outcomes by verdict (nonzero only).
	Last map[string]int `json:"last"`
}

// view returns hid's block, or nil when this process has counted no
// heartbeat from it.
func (c *reconcileCounters) view(hid string) *reconcileView {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.by[hid]
	if t == nil {
		return nil
	}
	v := &reconcileView{Since: t.since, LastAt: t.lastAt, Counts: make(map[string]int64, len(reconcileVerdicts)), Last: make(map[string]int, len(t.last))}
	for _, k := range reconcileVerdicts {
		v.Counts[k] = t.counts[k]
	}
	for k, n := range t.last {
		v.Last[k] = n
	}
	return v
}

// totals sums every host's cumulative counts by verdict, for /metrics (no
// host label: host text never becomes a metric label).
func (c *reconcileCounters) totals() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(reconcileVerdicts))
	for _, k := range reconcileVerdicts {
		out[k] = 0
	}
	for _, t := range c.by {
		for _, k := range reconcileVerdicts {
			out[k] += t.counts[k]
		}
	}
	return out
}
