package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limits mirror Claude Code's own inbox rules (CLAUDE.md: "at most 100 held,
// 50 accepted for reading; identical repeats within a short window are
// dropped. Mirror those limits."). Measured: the inbox itself
// delivered identical bodies sent within a fraction of a second.
//
// Rate limits are keyed on the AUTHENTICATED node (the whois identity), never
// on the sender-claimed from_session: a node that rotates from_session shares
// one per-node aggregate bucket. from_session survives only as a secondary
// sub-bucket under that aggregate. All bucket maps are bounded and idle
// buckets are evicted (a bucket idle for its full refill time is equivalent
// to a fresh one, so eviction loses nothing).
type Limits struct {
	mu        sync.Mutex
	now       func() time.Time
	dedupeIn  time.Duration
	burst     int // per from_session sub-bucket
	nodeBurst int // per-node aggregate across all of that node's sessions
	refill    time.Duration

	maxNodes           int           // distinct nodes tracked; beyond it new nodes are refused
	maxSessionsPerNode int           // distinct from_session sub-buckets per node; beyond it they share one overflow bucket
	pruneEvery         time.Duration // idle-eviction sweep interval (on access)
	lastPrune          time.Time

	seen  map[string]time.Time  // sha256(target|body) -> last accepted
	nodes map[string]*nodeLimit // authenticated node key -> buckets
}

type bucket struct {
	tokens float64
	last   time.Time
}

type nodeLimit struct {
	agg      bucket
	sessions map[string]*bucket
	overflow *bucket
}

const (
	defaultMaxNodes           = 1024
	defaultMaxSessionsPerNode = 64
	defaultPruneEvery         = 30 * time.Second
	maxSessionKeyLen          = 128
)

// Describe states the configured limits, for the 429 reason text, e.g.
// "50 per session, 100 per node, refill 1/s". It reads the values the
// limiter enforces, so the text cannot drift from the configuration.
func (l *Limits) Describe() string {
	refill := "1/s"
	if l.refill != time.Second {
		refill = "1 per " + l.refill.String()
	}
	return fmt.Sprintf("%d per session, %d per node, refill %s", l.burst, l.nodeBurst, refill)
}

// NewLimits builds the limiter: identical (target, body) within dedupeIn is
// dropped; each from_session sub-bucket gets burst tokens refilled one per
// refill, and each authenticated node gets an aggregate bucket of 2*burst.
func NewLimits(dedupeIn time.Duration, burst int, refill time.Duration) *Limits {
	if dedupeIn <= 0 {
		dedupeIn = 10 * time.Second
	}
	if burst <= 0 {
		burst = 50
	}
	if refill <= 0 {
		refill = time.Second
	}
	return &Limits{
		now: time.Now, dedupeIn: dedupeIn, burst: burst, nodeBurst: 2 * burst, refill: refill,
		maxNodes: defaultMaxNodes, maxSessionsPerNode: defaultMaxSessionsPerNode, pruneEvery: defaultPruneEvery,
		seen: map[string]time.Time{}, nodes: map[string]*nodeLimit{},
	}
}

// Duplicate reports whether target+body repeats an accepted message inside
// the window, and records it otherwise.
func (l *Limits) Duplicate(target, body string) bool {
	h := sha256.Sum256([]byte(target + "\x00" + body))
	k := hex.EncodeToString(h[:])
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	if last, ok := l.seen[k]; ok && t.Sub(last) < l.dedupeIn {
		return true
	}
	l.seen[k] = t
	// bounded: drop entries older than the window
	if len(l.seen) > 4096 {
		for kk, tt := range l.seen {
			if t.Sub(tt) >= l.dedupeIn {
				delete(l.seen, kk)
			}
		}
	}
	return false
}

// Allow takes one token for sender with no session sub-bucket distinction;
// false means the burst is exhausted. It is AllowFrom(sender, "").
func (l *Limits) Allow(sender string) bool {
	return l.AllowFrom(sender, "")
}

// AllowFrom takes one token for the authenticated node and its claimed
// session; false means a limit was hit.
func (l *Limits) AllowFrom(node, session string) bool {
	ok, _ := l.Take(node, session)
	return ok
}

// Take is AllowFrom that also reports, on refusal, how long until a retry can
// succeed. node must be the authenticated identity; an empty node cannot be
// attributed and is refused (cannot-determine denies).
func (l *Limits) Take(node, session string) (bool, time.Duration) {
	if strings.TrimSpace(node) == "" {
		return false, l.refill
	}
	session = boundKey(session)
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	l.maybePrune(t, false)
	n, ok := l.nodes[node]
	if !ok {
		if len(l.nodes) >= l.maxNodes {
			l.maybePrune(t, true)
		}
		if len(l.nodes) >= l.maxNodes {
			return false, l.refill // table full of busy nodes: fail closed
		}
		n = &nodeLimit{agg: bucket{tokens: float64(l.nodeBurst), last: t}, sessions: map[string]*bucket{}}
		l.nodes[node] = n
	}
	sb, ok := n.sessions[session]
	if !ok {
		if len(n.sessions) >= l.maxSessionsPerNode {
			l.pruneNode(n, t)
		}
		if len(n.sessions) >= l.maxSessionsPerNode {
			// rotating sessions share one overflow bucket, still under the aggregate
			if n.overflow == nil {
				n.overflow = &bucket{tokens: float64(l.burst), last: t}
			}
			sb = n.overflow
		} else {
			sb = &bucket{tokens: float64(l.burst), last: t}
			n.sessions[session] = sb
		}
	}
	l.fill(&n.agg, l.nodeBurst, t)
	l.fill(sb, l.burst, t)
	if n.agg.tokens < 1 || sb.tokens < 1 {
		wait := 0.0
		if n.agg.tokens < 1 {
			wait = math.Max(wait, 1-n.agg.tokens)
		}
		if sb.tokens < 1 {
			wait = math.Max(wait, 1-sb.tokens)
		}
		return false, time.Duration(wait * float64(l.refill))
	}
	n.agg.tokens--
	sb.tokens--
	return true, 0
}

// Tracked reports the node and session-bucket counts held (for tests and
// diagnostics).
func (l *Limits) Tracked() (nodes, sessions int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, n := range l.nodes {
		sessions += len(n.sessions)
		if n.overflow != nil {
			sessions++
		}
	}
	return len(l.nodes), sessions
}

// Prune evicts idle buckets now.
func (l *Limits) Prune() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.maybePrune(l.now(), true)
}

func (l *Limits) fill(b *bucket, capacity int, t time.Time) {
	b.tokens += t.Sub(b.last).Seconds() / l.refill.Seconds()
	if b.tokens > float64(capacity) {
		b.tokens = float64(capacity)
	}
	b.last = t
}

// full reports whether b would be at capacity at t, without mutating it.
func (l *Limits) full(b *bucket, capacity int, t time.Time) bool {
	return b.tokens+t.Sub(b.last).Seconds()/l.refill.Seconds() >= float64(capacity)
}

func (l *Limits) pruneNode(n *nodeLimit, t time.Time) {
	for k, b := range n.sessions {
		if l.full(b, l.burst, t) {
			delete(n.sessions, k)
		}
	}
	if n.overflow != nil && l.full(n.overflow, l.burst, t) {
		n.overflow = nil
	}
}

// maybePrune sweeps idle buckets when pruneEvery has elapsed (or force).
// Caller holds mu.
func (l *Limits) maybePrune(t time.Time, force bool) {
	if !force && t.Sub(l.lastPrune) < l.pruneEvery {
		return
	}
	l.lastPrune = t
	for k, n := range l.nodes {
		l.pruneNode(n, t)
		if len(n.sessions) == 0 && n.overflow == nil && l.full(&n.agg, l.nodeBurst, t) {
			delete(l.nodes, k)
		}
	}
}

// boundKey keeps an attacker-chosen session string from inflating memory.
func boundKey(s string) string {
	if len(s) <= maxSessionKeyLen {
		return s
	}
	h := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(h[:])
}

// NodeKey is the limiter key for an authenticated identity: the stable
// tailnet NodeID when whois returned one, else the lowercased node name
// (dev loopback has no NodeID). Empty means the identity cannot be keyed.
func NodeKey(nodeID int64, node string) string {
	if nodeID != 0 {
		return "id:" + strconv.FormatInt(nodeID, 10)
	}
	if n := strings.ToLower(strings.TrimSpace(node)); n != "" {
		return "name:" + n
	}
	return ""
}
