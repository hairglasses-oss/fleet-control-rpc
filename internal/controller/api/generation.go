package api

import (
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

// Generation change kinds. A heartbeat whose agent generation
// differs from the host's previous one is a reboot when both boot ids are
// known and differ, and an agent restart when the boot is the same (or not
// known on either side) but the agent process start differs.
const (
	GenReboot       = "reboot"
	GenAgentRestart = "agent_restart"
)

// GenerationChangeKinds is the fixed label set of
// fleet_agent_generation_changes_total.
var GenerationChangeKinds = accounting.GenerationChangeKinds

// generationChange is the newest change seen for one host.
type generationChange struct {
	Kind           string    `json:"kind"`
	At             time.Time `json:"at"`
	FromBootID     string    `json:"from_boot_id,omitempty"`
	ToBootID       string    `json:"to_boot_id,omitempty"`
	FromAgentStart time.Time `json:"from_agent_start"`
	ToAgentStart   time.Time `json:"to_agent_start"`
}

type generationState struct {
	cur       agent.Generation
	firstSeen time.Time
	lastSeen  time.Time
	counts    map[string]int64
	last      *generationChange
}

// generationTracker is the process-local, per-host record of agent
// generations. It is observe-only: nothing reads it to renew, release or
// settle a placement. A controller restart forgets it, so the first
// generation-carrying heartbeat after a restart is a baseline, never a change.
type generationTracker struct {
	mu sync.Mutex
	by map[string]*generationState
}

// record notes hb's generation for hid at now and returns the change kind, or
// "" when there is no generation, no previous one, or no difference. A boot id
// that is not boot-id shaped is dropped (treated as unknown), never refused:
// a heartbeat is never rejected for its generation.
func (g *generationTracker) record(hid string, gen *agent.Generation, now time.Time) string {
	if gen == nil || gen.AgentStart.IsZero() {
		return ""
	}
	next := agent.Generation{AgentStart: gen.AgentStart.UTC()}
	if agent.ValidBootID(gen.BootID) {
		next.BootID = gen.BootID
	}
	now = now.UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.by == nil {
		g.by = map[string]*generationState{}
	}
	st := g.by[hid]
	if st == nil {
		g.by[hid] = &generationState{cur: next, firstSeen: now, lastSeen: now, counts: map[string]int64{}}
		return ""
	}
	st.lastSeen = now
	prev := st.cur
	kind := ""
	switch {
	case prev.BootID != "" && next.BootID != "" && prev.BootID != next.BootID:
		kind = GenReboot
	case !prev.AgentStart.Equal(next.AgentStart):
		kind = GenAgentRestart
	}
	if kind == "" {
		if st.cur.BootID == "" {
			st.cur.BootID = next.BootID // the same process now reads its boot id
		}
		return ""
	}
	st.counts[kind]++
	st.last = &generationChange{Kind: kind, At: now, FromBootID: prev.BootID, ToBootID: next.BootID, FromAgentStart: prev.AgentStart, ToAgentStart: next.AgentStart}
	st.cur = next
	return kind
}

// generationView is GET /v1/fleet's per-host generation block.
type generationView struct {
	BootID     string    `json:"boot_id,omitempty"`
	AgentStart time.Time `json:"agent_start"`
	// FirstSeen is when this controller process first saw a generation from
	// the host; Changes count from then on.
	FirstSeen  time.Time         `json:"first_seen"`
	LastSeen   time.Time         `json:"last_seen"`
	Changes    map[string]int64  `json:"changes"`
	LastChange *generationChange `json:"last_change"`
}

// view returns hid's block, or nil when no generation-carrying heartbeat from
// it reached this process.
func (g *generationTracker) view(hid string) *generationView {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.by[hid]
	if st == nil {
		return nil
	}
	v := &generationView{BootID: st.cur.BootID, AgentStart: st.cur.AgentStart, FirstSeen: st.firstSeen, LastSeen: st.lastSeen, Changes: make(map[string]int64, len(GenerationChangeKinds))}
	for _, k := range GenerationChangeKinds {
		v.Changes[k] = st.counts[k]
	}
	if st.last != nil {
		c := *st.last
		v.LastChange = &c
	}
	return v
}

// totals sums every host's changes by kind, for /metrics (no host label).
func (g *generationTracker) totals() map[string]int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int64, len(GenerationChangeKinds))
	for _, k := range GenerationChangeKinds {
		out[k] = 0
	}
	for _, st := range g.by {
		for _, k := range GenerationChangeKinds {
			out[k] += st.counts[k]
		}
	}
	return out
}
