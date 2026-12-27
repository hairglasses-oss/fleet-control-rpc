package relayrev

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/drain"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Defaults: one poll per host per 5 minutes, 3 s per request, 4 at a time.
const (
	DefaultInterval = 5 * time.Minute
	DefaultTimeout  = 3 * time.Second
	DefaultMaxConc  = 4
	maxBody         = 1 << 20
)

// Short error reasons. They are fixed strings: no host name, address or
// remote text ever reaches an observation or a log line.
const (
	ReasonTimeout     = "timeout"
	ReasonUnreachable = "unreachable"
	ReasonNoAddress   = "no_address"
	ReasonNoBuild     = "no_build_info"
	ReasonBadBuild    = "bad_build_info"
	ReasonReadBody    = "read_error"
)

// OutcomeOK is the outcome of a poll that read a build.
const OutcomeOK = "ok"

// Counter is the process-local fleet_controller_relay_polls_total counter. Its
// zero value is ready to use and a nil *Counter ignores Add.
type Counter struct {
	mu sync.Mutex
	n  map[string]int64
}

// Add counts one poll under outcome. An outcome outside
// accounting.RelayPollOutcomes is counted as "other".
func (c *Counter) Add(outcome string) {
	if c == nil {
		return
	}
	if !slices.Contains(accounting.RelayPollOutcomes, outcome) {
		outcome = "other"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int64{}
	}
	c.n[outcome]++
}

// Snapshot returns a copy of the counts.
func (c *Counter) Snapshot() map[string]int64 {
	if c == nil {
		return map[string]int64{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.n))
	for k, v := range c.n {
		out[k] = v
	}
	return out
}

// Observation is the last known relay build of one host.
type Observation struct {
	Revision string
	Modified bool
	// ObservedAt is when Revision was last read. When no poll ever succeeded it
	// is the time of the last failed attempt, and Revision is empty.
	ObservedAt time.Time
	// Error is a short reason the most recent poll failed; empty after a
	// success. Revision and Modified keep the last success.
	Error string
}

// Fetch GETs url and returns the HTTP status and body (capped by the caller).
// A non-nil error means the exchange did not complete.
type Fetch func(ctx context.Context, url string) (status int, body []byte, err error)

// HTTPFetch adapts an http.Client to Fetch, capping the body at 1 MiB.
func HTTPFetch(c *http.Client) Fetch {
	return func(ctx context.Context, url string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return 0, nil, err
		}
		resp, err := c.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		return resp.StatusCode, b, err
	}
}

// Poller keeps the last relay build per host in memory. The state is derived
// and cheap to rebuild within one Interval after a restart, so it has no
// schema, no migration and no write path in the store.
type Poller struct {
	Store model.Store
	Fetch Fetch
	// Exclude is the placement exclusion (exclude.Policy.Check); a host it
	// excludes is never polled. Nil excludes nothing.
	Exclude func(model.Host) (string, bool)
	// Enrolled names the hosts that run a relay (ParseEnrolled). Empty means
	// every agent-host does, which is the behaviour before the list existed.
	// When set, an agent-host matching none of its names is never polled and
	// reads not_applicable (Applicable).
	Enrolled  []string
	Aliases   map[string][]string
	Interval  time.Duration // default DefaultInterval
	Timeout   time.Duration // default DefaultTimeout
	MaxConc   int           // default DefaultMaxConc
	RelayPort int           // default drain.DefaultRelayPort
	Now       func() time.Time
	// Polls, when set, counts every poll by outcome (count only, no host).
	Polls *Counter
	// Logf receives outcome counts only, never host text. May be nil.
	Logf func(string, ...any)

	mu      sync.Mutex
	obs     map[string]Observation
	lastTry map[string]time.Time
}

func (p *Poller) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Poller) interval() time.Duration {
	if p.Interval > 0 {
		return p.Interval
	}
	return DefaultInterval
}

func (p *Poller) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return DefaultTimeout
}

func (p *Poller) maxConc() int {
	if p.MaxConc > 0 {
		return p.MaxConc
	}
	return DefaultMaxConc
}

func (p *Poller) port() int {
	if p.RelayPort > 0 {
		return p.RelayPort
	}
	return drain.DefaultRelayPort
}

// Observation returns the last observation for hid; false when the host was
// never polled.
func (p *Poller) Observation(hid string) (Observation, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	o, ok := p.obs[hid]
	return o, ok
}

// Poll polls every eligible host that has not been tried within Interval, at
// most MaxConc at a time, and returns when all are done or ctx ends. Eligible
// means tag agent-host, not excluded and, when Enrolled is set, listed in it. A host that stops being eligible is
// forgotten. It is meant for the controller tick's goroutine, never for a
// request path. The rate limit counts attempts, so a failing host is retried
// every Interval, not every tick.
func (p *Poller) Poll(ctx context.Context) error {
	snaps, err := p.Store.Snapshots(ctx)
	if err != nil {
		return fmt.Errorf("relayrev: snapshots: %w", err)
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Host.Hid < snaps[j].Host.Hid })
	now := p.now()

	p.mu.Lock()
	if p.obs == nil {
		p.obs, p.lastTry = map[string]Observation{}, map[string]time.Time{}
	}
	eligible := map[string]bool{}
	var due []model.Host
	for _, sn := range snaps {
		h := sn.Host
		if !p.eligible(h) {
			continue
		}
		eligible[h.Hid] = true
		if t, ok := p.lastTry[h.Hid]; ok && now.Sub(t) < p.interval() {
			continue
		}
		p.lastTry[h.Hid] = now
		due = append(due, h)
	}
	for hid := range p.obs {
		if !eligible[hid] {
			delete(p.obs, hid)
			delete(p.lastTry, hid)
		}
	}
	p.mu.Unlock()

	sem := make(chan struct{}, p.maxConc())
	var wg sync.WaitGroup
	counts := map[string]int{}
	var cmu sync.Mutex
	for _, h := range due {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(h model.Host) {
			defer wg.Done()
			defer func() { <-sem }()
			outcome := p.pollOne(ctx, h, now)
			p.Polls.Add(outcome)
			cmu.Lock()
			counts[outcome]++
			cmu.Unlock()
		}(h)
	}
	wg.Wait()
	if p.Logf != nil && len(due) > 0 {
		keys := make([]string, 0, len(counts))
		for k := range counts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
		}
		p.Logf("relayrev: polled %d host(s): %s", len(due), strings.Join(parts, " "))
	}
	return ctx.Err()
}

func (p *Poller) eligible(h model.Host) bool {
	if h.Tag != model.TagAgentHost {
		return false
	}
	if p.Exclude != nil {
		if _, ex := p.Exclude(h); ex {
			return false
		}
	}
	return p.Applicable(h)
}

// ParseEnrolled splits a comma-separated host list (the -relay-hosts flag),
// dropping blanks and lowercasing, so matching is case-insensitive.
func ParseEnrolled(csv string) []string {
	var out []string
	for _, n := range strings.Split(csv, ",") {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// Applicable reports whether a relay is expected on h: always when Enrolled is
// empty, else only when one of h's hid, registry_name or ssh alias is listed
// (case-insensitive, the names exclude.Static checks). It says nothing about
// the tag or the exclusion; callers apply those first.
func (p *Poller) Applicable(h model.Host) bool {
	if len(p.Enrolled) == 0 {
		return true
	}
	names := []string{h.Hid, h.RegistryName, h.SSHAlias}
	if len(p.Aliases) > 0 {
		names = append(names, p.Aliases[h.Hid]...)
	}
	for _, n := range names {
		if n = strings.ToLower(strings.TrimSpace(n)); n == "" {
			continue
		}
		if slices.Contains(p.Enrolled, n) {
			return true
		}
	}
	return false
}

// pollOne fetches one host and records the observation. It returns the
// outcome: "ok" or the error reason.
func (p *Poller) pollOne(ctx context.Context, h model.Host, at time.Time) string {
	rev, mod, reason := p.fetch(ctx, h)
	p.mu.Lock()
	defer p.mu.Unlock()
	o := p.obs[h.Hid]
	if reason == "" {
		o = Observation{Revision: rev, Modified: mod, ObservedAt: at}
		p.obs[h.Hid] = o
		return OutcomeOK
	}
	o.Error = reason
	if o.Revision == "" {
		o.ObservedAt = at
	}
	p.obs[h.Hid] = o
	return reason
}

func (p *Poller) fetch(ctx context.Context, h model.Host) (rev string, mod bool, reason string) {
	addr := drain.Address(h)
	if addr == "" {
		return "", false, ReasonNoAddress
	}
	url := "http://" + net.JoinHostPort(addr, fmt.Sprint(p.port())) + "/metrics"
	cctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	status, body, err := p.Fetch(cctx, url)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || cctx.Err() != nil {
			return "", false, ReasonTimeout
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return "", false, ReasonTimeout
		}
		if status == 0 && len(body) == 0 {
			return "", false, ReasonUnreachable
		}
		return "", false, ReasonReadBody
	}
	if status != http.StatusOK {
		return "", false, fmt.Sprintf("http_%d", status)
	}
	rev, mod, perr := ParseBuildInfo(strings.NewReader(string(body)))
	switch {
	case errors.Is(perr, ErrNoBuildInfo):
		return "", false, ReasonNoBuild
	case perr != nil:
		return "", false, ReasonBadBuild
	}
	return rev, mod, ""
}
