package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/tick"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// qLauncher starts every unit it is given and records them. While gate is set
// Launch blocks on it, after signalling entered.
type qLauncher struct {
	mu      sync.Mutex
	specs   []agent.LaunchSpec
	gate    chan struct{}
	entered chan struct{}
}

func (l *qLauncher) Launch(_ context.Context, _ model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	l.mu.Lock()
	l.specs = append(l.specs, spec)
	g, en := l.gate, l.entered
	l.mu.Unlock()
	if en != nil {
		select {
		case en <- struct{}{}:
		default:
		}
	}
	if g != nil {
		<-g
	}
	return agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: spec.Unit(), State: "started"}, nil
}

func (l *qLauncher) Stop(context.Context, model.Host, string, string) error { return nil }

func (l *qLauncher) ids() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range l.specs {
		out = append(out, s.PlacementID)
	}
	return out
}

// qPlacer picks the first host with a free seat. deny makes a request miss;
// force chooses a host whatever its seats (to lose the seat race at acquire).
type qPlacer struct {
	mu    sync.Mutex
	deny  func(req model.Request) bool
	force string
	calls int
	cause string // rejection cause recorded for a denied host (default "class")
}

func (p *qPlacer) Decide(snaps []model.HostSnapshot, req model.Request, now time.Time) model.Decision {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	d := model.Decision{At: now, Candidates: []model.Candidate{}}
	deny := p.deny != nil && p.deny(req)
	for _, sn := range snaps {
		c := model.Candidate{Hid: sn.Host.Hid, SeatsFree: sn.SeatsFree}
		switch {
		case deny:
			c.Reasons, c.Cause = []string{"denied by the test placer"}, "class"
			if p.cause != "" {
				c.Cause = p.cause
			}
		case p.force == sn.Host.Hid || sn.SeatsFree > 0:
			c.Eligible = true
		default:
			c.Reasons, c.Cause = []string{"no free seat"}, "seats"
		}
		d.Candidates = append(d.Candidates, c)
		if c.Eligible && d.Chosen == "" {
			d.Chosen = sn.Host.Hid
		}
	}
	d.Reason = "test: first eligible host"
	if d.Chosen == "" {
		d.Reason = "no eligible host"
	}
	return d
}

type qrig struct {
	t      *testing.T
	st     *store.Store
	srv    *Server
	h      http.Handler
	l      *qLauncher
	pl     *qPlacer
	mu     sync.Mutex
	clk    time.Time
	events []model.Placement
}

func newQRig(t *testing.T) *qrig {
	t.Helper()
	return newQRigAt(t, filepath.Join(t.TempDir(), "fcp.db"), &qLauncher{})
}

func newQRigAt(t *testing.T, path string, l *qLauncher) *qrig {
	t.Helper()
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r := &qrig{t: t, st: st, l: l, pl: &qPlacer{}, clk: t0}
	wt := StaticWhois{"198.51.100.20": {Name: "unraid", Tags: []string{"tag:svc"}, IP: "198.51.100.20"}}
	for k, v := range whoisTable {
		wt[k] = v
	}
	r.srv = &Server{
		Store: st, Launcher: l, Placer: r.pl, Whois: wt,
		Services: NewServicesFile(t.TempDir() + "/absent.json"),
		Now:      r.now,
		Flag:     func() bool { return true },
		Evidence: func(p model.Placement) { r.mu.Lock(); r.events = append(r.events, p); r.mu.Unlock() },
		Logf:     func(f string, a ...any) { t.Logf(f, a...) },
	}
	r.h = r.srv.Handler()
	return r
}

func (r *qrig) now() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.clk }
func (r *qrig) advance(d time.Duration) {
	r.mu.Lock()
	r.clk = r.clk.Add(d)
	r.mu.Unlock()
}

func (r *qrig) host(hid string, seats int) {
	r.t.Helper()
	ctx := context.Background()
	rh := model.RegistryHost{Hid: hid, RegistryName: hid + "-reg", SSHAlias: hid, Platform: "linux"}
	if err := r.st.EnsureHost(ctx, rh, t0); err != nil {
		r.t.Fatal(err)
	}
	rep := agent.HostReport{
		Schema: agent.SchemaHost, Hid: hid, Tag: model.TagAgentHost,
		Report: probe.Report{Schema: probe.Schema, Host: hid, ObservedAt: t0, Seats: probe.Seats{Count: seats}},
	}
	if err := r.st.ApplyHostReport(ctx, rep, t0); err != nil {
		r.t.Fatal(err)
	}
	v := t0
	if err := r.st.SetVerification(ctx, hid, &v, "digest-a", t0); err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.SetHostState(ctx, hid, model.HostActive, "verified", t0); err != nil {
		r.t.Fatal(err)
	}
}

func (r *qrig) do(method, path, remote string, body any) (int, map[string]any) {
	r.t.Helper()
	var rd *bytes.Reader
	if body == nil {
		rd = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			r.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = remote
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m
}

// post runs POST /v1/run as studio-host.
func (r *qrig) post(mut func(m map[string]any)) (int, map[string]any) {
	r.t.Helper()
	return r.do("POST", "/v1/run", addrNode1, runReq(mut))
}

func (r *qrig) get(id string) model.Placement {
	r.t.Helper()
	p, err := r.st.Placement(context.Background(), id)
	if err != nil {
		r.t.Fatalf("placement %s: %v", id, err)
	}
	return p
}

func (r *qrig) pass() QueuePassStats { return r.srv.RunQueuePass(context.Background()) }

func (r *qrig) free(id string) {
	r.t.Helper()
	zero := 0
	if err := r.st.Release(context.Background(), id, "exited", &zero, r.now()); err != nil {
		r.t.Fatalf("release %s: %v", id, err)
	}
}

func idOf(m map[string]any) string { s, _ := m["placement_id"].(string); return s }

func withWait(sec int, more ...func(m map[string]any)) func(m map[string]any) {
	return func(m map[string]any) {
		m["max_wait_s"] = sec
		for _, f := range more {
			f(m)
		}
	}
}

func keysSorted(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Golden: a body without max_wait_s ends 409 FAILED on every miss reason, with
// no queue block; the same body with max_wait_s waits instead.
func TestQueueOptOutGoldenAndOptInWaits(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(r *qrig)
		mut    func(m map[string]any)
		reason string
	}{
		{"no eligible host", func(r *qrig) {}, nil, "no eligible host"},
		{"repo lock held", func(r *qrig) {
			r.host("node-1", 2)
			if c, _ := r.post(func(m map[string]any) { m["kind"] = "job"; m["lock_repo"] = "repo-a" }); c != 201 {
				t.Fatalf("first gate %d", c)
			}
		}, func(m map[string]any) { m["kind"] = "job"; m["lock_repo"] = "repo-a" }, "lock:repo:repo-a held by placement "},
		{"no free seat at acquire", func(r *qrig) {
			r.host("node-1", 1)
			if c, _ := r.post(nil); c != 201 {
				t.Fatalf("occupier %d", c)
			}
			r.pl.force = "node-1"
		}, nil, "no free seat at acquire"},
		{"marathon cap", func(r *qrig) {
			r.host("node-1", 4)
			for i := 0; i < 2; i++ {
				if c, _ := r.post(func(m map[string]any) { m["profile"] = "marathon"; delete(m, "classes") }); c != 201 {
					t.Fatalf("marathon %d: %d", i, c)
				}
			}
		}, func(m map[string]any) { m["profile"] = "marathon"; delete(m, "classes") }, "quota: marathon cap 2 of 4 seats (70%) reached, 2 marathon placements active"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newQRig(t)
			c.setup(r)
			code, body := r.post(c.mut)
			if code != 409 || body["state"] != "FAILED" || !strings.HasPrefix(body["reason"].(string), c.reason) {
				t.Fatalf("opt-out: %d %v", code, body)
			}
			if _, has := body["queue"]; has {
				t.Errorf("opt-out reply carries a queue block: %v", body["queue"])
			}
			if p := r.get(idOf(body)); p.Queue != nil || p.State != model.PlFailed {
				t.Errorf("opt-out row: state %s queue %v", p.State, p.Queue)
			}
			// The same request with max_wait_s: 202 QUEUED, unplaced, queue block.
			mut := c.mut
			code, body = r.post(withWait(600, func(m map[string]any) {
				if mut != nil {
					mut(m)
				}
			}))
			if code != 202 || body["state"] != "QUEUED" || !strings.HasPrefix(body["reason"].(string), c.reason) {
				t.Fatalf("opt-in: %d %v", code, body)
			}
			q := body["queue"].(map[string]any)
			if q["attempts"] != 1.0 || q["deadline"] != "2026-11-08T01:40:00Z" || q["enqueued_at"] != "2026-11-08T01:30:00Z" ||
				q["next_attempt_at"] == nil || !strings.HasPrefix(q["last_reason"].(string), c.reason) {
				t.Errorf("queue block %v", q)
			}
			if d := body["decision"].(map[string]any); d["chosen"] != nil && d["chosen"] != "" {
				t.Errorf("queued row has a chosen host: %v", d["chosen"])
			}
			if p := r.get(idOf(body)); p.Queue == nil || p.Decision.Chosen != "" {
				t.Errorf("stored queued row: %+v", p)
			}
		})
	}
}

// A refusal that waiting cannot change (every host excluded by policy) fails at
// once exactly as today, even for a request that sent max_wait_s.
func TestQueuePermanentRefusalFailsAtOnce(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	r.pl.deny = func(model.Request) bool { return true }
	r.pl.cause = "excluded"
	code, b := r.post(withWait(600))
	if code != 409 || b["state"] != "FAILED" || b["reason"] != "no eligible host" {
		t.Fatalf("permanent refusal with max_wait_s: %d %v", code, b)
	}
	if _, has := b["queue"]; has || r.get(idOf(b)).Queue != nil {
		t.Errorf("a refused request got a queue block")
	}
	// Control: the same miss with a transient cause waits.
	r.pl.cause = "seats"
	if code, b = r.post(withWait(600)); code != 202 {
		t.Errorf("transient cause: %d %v", code, b)
	}
}

func TestQueueValidation(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	n0 := r.pl.calls
	for name, mut := range map[string]func(m map[string]any){
		"too long":              func(m map[string]any) { m["max_wait_s"] = 86401 },
		"negative":              func(m map[string]any) { m["max_wait_s"] = -1 },
		"not_before alone":      func(m map[string]any) { m["not_before"] = "2026-11-08T02:00:00Z" },
		"dry run":               func(m map[string]any) { m["max_wait_s"] = 10; m["dry_run"] = true },
		"not_before past limit": func(m map[string]any) { m["max_wait_s"] = 60; m["not_before"] = "2026-11-08T03:00:00Z" },
		"not_before not rfc3339": func(m map[string]any) {
			m["max_wait_s"] = 60
			m["not_before"] = "tomorrow"
		},
	} {
		if code, body := r.post(mut); code != 400 {
			t.Errorf("%s: %d %v, want 400", name, code, body)
		}
	}
	if r.pl.calls != n0 {
		t.Errorf("a refused request reached the placer")
	}
	if ps, _ := r.st.Placements(context.Background(), nil, 10); len(ps) != 0 {
		t.Errorf("refused requests recorded %d placements", len(ps))
	}
	// max_wait_s 0 is the opt-out, not an error.
	if code, _ := r.post(func(m map[string]any) { m["max_wait_s"] = 0 }); code != 201 {
		t.Errorf("max_wait_s 0: %d", code)
	}
}

func TestQueueNeedsQueueStore(t *testing.T) {
	r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
	if w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["max_wait_s"] = 60 })); w.Code != http.StatusNotImplemented {
		t.Fatalf("code %d %q, want 501", w.Code, w.Body.String())
	}
	if len(r.store.order) != 0 {
		t.Errorf("recorded %v", r.store.order)
	}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != http.StatusCreated {
		t.Errorf("opt-out on the same store: %d", w.Code)
	}
	if w := r.do("DELETE", "/v1/placements/x", addrNode1, nil); w.Code != http.StatusNotImplemented {
		t.Errorf("cancel without a queue store: %d", w.Code)
	}
}

func TestQueueSeatFreedThenOnePassLaunches(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	code, a := r.post(nil)
	if code != 201 {
		t.Fatalf("occupier %d %v", code, a)
	}
	code, b := r.post(withWait(600))
	if code != 202 || b["state"] != "QUEUED" {
		t.Fatalf("queued: %d %v", code, b)
	}
	bid := idOf(b)

	// Not yet due: nothing is attempted.
	r.advance(10 * time.Second)
	if st := r.pass(); st.Attempted != 0 {
		t.Fatalf("pass before next_attempt_at attempted %d", st.Attempted)
	}
	// Due, seat still taken: attempts 2, backoff(2), still QUEUED.
	r.advance(60 * time.Second)
	if st := r.pass(); st.Attempted != 1 || st.Launched != 0 {
		t.Fatalf("second pass: %+v", st)
	}
	p := r.get(bid)
	if p.State != model.PlQueued || p.Queue.Attempts != 2 || p.Decision.Chosen != "" {
		t.Fatalf("after a miss: %s %+v", p.State, p.Queue)
	}
	if got, want := p.Queue.NextAttemptAt.Sub(r.now()), queueBackoff(bid, 2); got != want {
		t.Errorf("next_attempt_at is %v after now, want %v", got, want)
	}
	if len(r.l.ids()) != 1 {
		t.Fatalf("launched while no seat was free: %v", r.l.ids())
	}

	r.free(idOf(a))
	r.advance(130 * time.Second)
	if st := r.pass(); st.Launched != 1 {
		t.Fatalf("pass after the seat freed: %+v", st)
	}
	p = r.get(bid)
	if p.State != model.PlRunning || p.Hid != "node-1" || p.Unit != "agent-"+bid+".scope" || p.SlotIndex == nil {
		t.Fatalf("launched row: %+v", p)
	}
	if ids := r.l.ids(); len(ids) != 2 || ids[1] != bid {
		t.Fatalf("launches %v", ids)
	}
	spec := r.l.specs[1]
	if !reflect.DeepEqual(spec.Cmd, []string{"claude", "--resume"}) || spec.Cwd != "/data/work" || spec.Kind != "agent" {
		t.Errorf("launch spec %+v", spec)
	}

	// The GET of the queued-then-launched placement has the shape of an
	// immediate run's, apart from the queue block.
	_, gb := r.do("GET", "/v1/placements/"+bid, addrNode1, nil)
	q, has := gb["queue"].(map[string]any)
	if !has || q["attempts"] != 3.0 || q["next_attempt_at"] != nil {
		t.Errorf("queue block after launch: %v", gb["queue"])
	}
	delete(gb, "queue")
	if !reflect.DeepEqual(keysSorted(a), keysSorted(gb)) {
		t.Errorf("keys differ: immediate run reply %v, queued-then-launched GET %v", keysSorted(a), keysSorted(gb))
	}
	if gb["state"] != "RUNNING" || gb["attach_hint"] != "tmux -L agent-"+bid+" attach" || gb["attach"] != "ssh -t node-1 tmux -L agent-"+bid+" attach" {
		t.Errorf("queued-then-launched GET: %v", gb)
	}
	// Evidence: the 202 at enqueue, then the launch.
	var states []string
	r.mu.Lock()
	for _, e := range r.events {
		if e.PlacementID == bid {
			states = append(states, e.State)
		}
	}
	r.mu.Unlock()
	if !reflect.DeepEqual(states, []string{"QUEUED", "RUNNING"}) {
		t.Errorf("evidence states for the queued request: %v", states)
	}
}

func TestQueueAcquireSeatLostIsTransient(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	if c, _ := r.post(nil); c != 201 {
		t.Fatal(c)
	}
	r.pl.force = "node-1" // the placer chooses node-1 although it has no seat
	code, b := r.post(withWait(600))
	if code != 202 || b["reason"] != "no free seat at acquire" {
		t.Fatalf("%d %v", code, b)
	}
	if p := r.get(idOf(b)); p.State != model.PlQueued || p.Decision.Chosen != "" || p.Decision.Reason != "no free seat at acquire" {
		t.Errorf("row after a lost seat race: %+v", p)
	}
}

func TestQueueRowHoldsNoLock(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 2)
	r.pl.deny = func(req model.Request) bool { return req.Classes["mem"] == "xl" }
	gate := func(m map[string]any) { m["kind"] = "job"; m["lock_repo"] = "repo-x" }
	code, q := r.post(withWait(600, gate, func(m map[string]any) { m["classes"] = map[string]string{"mem": "xl"} }))
	if code != 202 {
		t.Fatalf("queued gate: %d %v", code, q)
	}
	if h, _ := r.st.RepoLockHolder(context.Background(), "repo-x", r.now()); h != "" {
		t.Fatalf("an unplaced queued request holds lock:repo: %q", h)
	}
	// An immediate run on that lock is not blocked by it.
	if code, b := r.post(gate); code != 201 {
		t.Fatalf("immediate run on the lock: %d %v", code, b)
	}
}

func TestQueuePerLockFIFO(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 4)
	r.pl.deny = func(req model.Request) bool { return req.Classes["mem"] == "xl" }
	gate := func(mem string) func(m map[string]any) {
		return func(m map[string]any) {
			m["kind"] = "job"
			m["lock_repo"] = "repo-f"
			m["classes"] = map[string]string{"mem": mem}
		}
	}
	// #1 cannot be placed (xl); #2 and #3 could be. They still wait behind it.
	var ids []string
	for i, mem := range []string{"xl", "l", "l"} {
		code, b := r.post(withWait(86400, gate(mem)))
		if code != 202 {
			t.Fatalf("enqueue %d: %d %v", i+1, code, b)
		}
		ids = append(ids, idOf(b))
		r.advance(time.Second)
	}
	if q := r.get(ids[1]).Queue; q.Attempts != 0 || !strings.Contains(q.LastReason, "queued request "+ids[0]+" ahead") {
		t.Errorf("#2 did not queue behind #1: %+v", q)
	}
	attempts := func(i int) int { return r.get(ids[i]).Queue.Attempts }

	r.advance(61 * time.Second)
	st := r.pass()
	if got := r.l.ids(); len(got) != 0 || st.Launched != 0 || st.Attempted != 1 {
		t.Fatalf("#1 cannot fit, #2 and #3 must not jump it: launches %v, %+v", got, st)
	}
	if attempts(0) != 2 || attempts(1) != 0 || attempts(2) != 0 {
		t.Fatalf("attempts %d %d %d, want 2 0 0", attempts(0), attempts(1), attempts(2))
	}

	r.pl.deny = nil
	r.advance(125 * time.Second)
	r.pass()
	if got := r.l.ids(); !reflect.DeepEqual(got, ids[:1]) {
		t.Fatalf("after #1 fits: launches %v, want #1 only", got)
	}
	if attempts(1) != 0 {
		t.Fatalf("#2 was tried in the pass that launched #1")
	}
	// #2 is tried next but the lock is held by #1.
	r.advance(time.Second)
	r.pass()
	if got := r.l.ids(); len(got) != 1 || attempts(1) != 1 || r.get(ids[1]).State != model.PlQueued {
		t.Fatalf("#2 while #1 runs: launches %v attempts %d", got, attempts(1))
	}
	if !strings.Contains(r.get(ids[1]).Queue.LastReason, "lock:repo:repo-f held by placement "+ids[0]) {
		t.Errorf("#2 reason %q", r.get(ids[1]).Queue.LastReason)
	}
	r.free(ids[0])
	r.advance(61 * time.Second)
	r.pass()
	r.advance(time.Second)
	r.pass() // #3 tried: the lock is held by #2
	if got := r.l.ids(); !reflect.DeepEqual(got, ids[:2]) {
		t.Fatalf("launches %v, want #1 then #2", got)
	}
	r.free(ids[1])
	r.advance(61 * time.Second)
	r.pass()
	if got := r.l.ids(); !reflect.DeepEqual(got, ids) {
		t.Fatalf("launch order %v, want enqueue order %v", got, ids)
	}
}

func TestQueueAcrossLocksOldestEffectiveAgeFirst(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	r.pl.deny = func(req model.Request) bool { return true }
	_, x := r.post(withWait(86400))
	r.advance(30 * time.Second)
	_, y := r.post(withWait(86400))
	r.advance(5 * time.Minute)
	// y has lost many more attempts than x, which more than makes up the 30 s
	// it was enqueued later: aging lifts a request that keeps missing.
	yq := *r.get(idOf(y)).Queue
	yq.Attempts = 6
	yq.NextAttemptAt = t0
	xq := *r.get(idOf(x)).Queue
	xq.NextAttemptAt = t0
	if err := r.st.UpdateQueue(context.Background(), idOf(y), 1, yq, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.st.UpdateQueue(context.Background(), idOf(x), 1, xq, nil); err != nil {
		t.Fatal(err)
	}
	r.pl.deny = nil
	r.pass()
	if got := r.l.ids(); !reflect.DeepEqual(got, []string{idOf(y)}) {
		t.Fatalf("one seat: launched %v, want y (older effective age) only", got)
	}
}

func TestQueueBackoffSequence(t *testing.T) {
	want := []time.Duration{60, 120, 240, 480, 960, 1920, 3600, 3600, 3600}
	for i, w := range want {
		base := w * time.Second
		got := queueBackoff("01ARZ3NDEKTSV4RRFFQ69G5FAV", i+1)
		if got > base || got < base-base/10 {
			t.Errorf("attempt %d: %v, want within 10%% below %v", i+1, got, base)
		}
		if again := queueBackoff("01ARZ3NDEKTSV4RRFFQ69G5FAV", i+1); again != got {
			t.Errorf("attempt %d: not deterministic: %v then %v", i+1, got, again)
		}
	}
	if queueBackoff("a", 40) > time.Hour || queueBackoff("a", 0) > time.Minute {
		t.Errorf("bounds: %v %v", queueBackoff("a", 40), queueBackoff("a", 0))
	}
	seen := map[time.Duration]bool{}
	for i := 0; i < 20; i++ {
		seen[queueBackoff(fmt.Sprintf("id-%d", i), 3)] = true
	}
	if len(seen) < 3 {
		t.Errorf("jitter does not vary with the placement id: %v", seen)
	}
}

func TestQueueRetryCapAndDeadline(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	r.srv.QueueRetryCap = 3
	r.pl.deny = func(model.Request) bool { return true }
	code, b := r.post(withWait(86400))
	if code != 202 {
		t.Fatal(code)
	}
	id := idOf(b)
	for i := 2; i <= 3; i++ {
		r.advance(time.Hour)
		r.pass()
		p := r.get(id)
		if i < 3 && (p.State != model.PlQueued || p.Queue.Attempts != i) {
			t.Fatalf("attempt %d: %s %+v", i, p.State, p.Queue)
		}
	}
	p := r.get(id)
	if p.State != model.PlFailed || p.Queue.EndedReason != "queue_retry_cap" || p.EndedAt == nil {
		t.Fatalf("after the cap: %s %+v", p.State, p.Queue)
	}
	_, g := r.do("GET", "/v1/placements/"+id, addrNode1, nil)
	if g["state"] != "FAILED" || g["reason"] != "queue_retry_cap" {
		t.Errorf("GET after the cap: %v %v", g["state"], g["reason"])
	}
	if rows, _ := r.st.Ledger(context.Background(), 10); len(rows) != 1 || rows[0].PlacementID != id {
		t.Errorf("ledger rows %v", rows)
	}

	// Deadline: ended queue_timeout even though its next attempt is not due.
	r2 := newQRig(t)
	r2.host("node-1", 1)
	r2.pl.deny = func(model.Request) bool { return true }
	_, b = r2.post(withWait(100))
	id2 := idOf(b)
	r2.advance(99 * time.Second)
	if st := r2.pass(); st.TimedOut != 0 {
		t.Fatalf("timed out before the deadline: %+v", st)
	}
	r2.advance(2 * time.Second)
	if st := r2.pass(); st.TimedOut != 1 {
		t.Fatalf("pass at the deadline: %+v", st)
	}
	p = r2.get(id2)
	if p.State != model.PlFailed || p.Queue.EndedReason != "queue_timeout" {
		t.Fatalf("after the deadline: %s %+v", p.State, p.Queue)
	}
	r2.pl.deny = nil
	r2.advance(time.Hour)
	r2.pass()
	if len(r2.l.ids()) != 0 {
		t.Errorf("a timed-out request launched: %v", r2.l.ids())
	}
}

func TestQueueNotBefore(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	n0 := r.pl.calls
	code, b := r.post(withWait(1800, func(m map[string]any) { m["not_before"] = "2026-11-08T01:35:00Z" }))
	if code != 202 || !strings.HasPrefix(b["reason"].(string), "not_before 2026-11-08T01:35:00Z") {
		t.Fatalf("%d %v", code, b)
	}
	if r.pl.calls != n0 {
		t.Errorf("a not_before request was decided before its time")
	}
	id := idOf(b)
	q := r.get(id).Queue
	if q.Attempts != 0 || q.NotBefore == nil || !q.NextAttemptAt.Equal(*q.NotBefore) {
		t.Fatalf("queue block %+v", q)
	}
	r.advance(4 * time.Minute) // 01:34
	if st := r.pass(); st.Attempted != 0 || r.pl.calls != n0 {
		t.Fatalf("attempted before not_before: %+v", st)
	}
	r.advance(2 * time.Minute) // 01:36
	if st := r.pass(); st.Launched != 1 {
		t.Fatalf("after not_before: %+v", st)
	}
	if p := r.get(id); p.State != model.PlRunning {
		t.Errorf("state %s", p.State)
	}
}

func TestQueueHaltBlocksLaunchesButNotTimeouts(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 2)
	ctx := context.Background()
	if err := r.st.RaiseHalt(ctx, model.HaltRecord{Reason: "test", RaisedBy: "t", RaisedAt: t0, ExpiresAt: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if code, b := r.post(nil); code != 503 {
		t.Fatalf("opt-out under HALT: %d %v", code, b)
	}
	if ps, _ := r.st.Placements(ctx, nil, 10); len(ps) != 0 {
		t.Fatalf("a refused request was recorded: %d", len(ps))
	}
	code, a := r.post(withWait(1800))
	_, short := r.post(withWait(100))
	if code != 202 || !strings.HasPrefix(a["reason"].(string), "HALTED") {
		t.Fatalf("opt-in under HALT: %d %v", code, a)
	}
	id := idOf(a)
	r.advance(10 * time.Minute)
	st := r.pass()
	if !st.Halted || st.Attempted != 0 || st.TimedOut != 1 {
		t.Fatalf("pass under HALT: %+v (the short request must time out, the long one wait)", st)
	}
	if p := r.get(id); p.State != model.PlQueued || p.Queue.Attempts != 1 {
		t.Fatalf("under HALT: %s %+v", p.State, p.Queue)
	}
	if p := r.get(idOf(short)); p.State != model.PlFailed || p.Queue.EndedReason != "queue_timeout" {
		t.Fatalf("short request under HALT: %s", p.State)
	}
	if len(r.l.ids()) != 0 {
		t.Fatalf("launched under HALT")
	}
	if _, err := r.st.ClearHalt(ctx, "t", r.now()); err != nil {
		t.Fatal(err)
	}
	if st := r.pass(); st.Launched != 1 || r.get(id).State != model.PlRunning {
		t.Fatalf("after clear: %+v %s", st, r.get(id).State)
	}
}

func TestQueueCancel(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	_, run := r.post(nil)
	r.pl.deny = func(model.Request) bool { return true }
	_, qd := r.post(withWait(600))
	qid := idOf(qd)

	// Other agent-host that is not the holder, and a mobile node, may not cancel.
	if c, _ := r.do("DELETE", "/v1/placements/"+qid, addrNode2, nil); c != 403 {
		t.Errorf("other node cancel: %d", c)
	}
	if c, _ := r.do("DELETE", "/v1/placements/"+qid, addrMobile, nil); c != 403 {
		t.Errorf("mobile cancel: %d", c)
	}
	if c, _ := r.do("DELETE", "/v1/placements/nope", addrNode1, nil); c != 404 {
		t.Errorf("unknown id: %d", c)
	}
	// A running placement answers 409 naming the state and is untouched.
	c, b := r.do("DELETE", "/v1/placements/"+idOf(run), addrNode1, nil)
	if c != 409 || !strings.Contains(b["error"].(string), "RUNNING") || r.get(idOf(run)).State != model.PlRunning {
		t.Errorf("cancel running: %d %v", c, b)
	}
	// The holder cancels the queued one.
	c, b = r.do("DELETE", "/v1/placements/"+qid, addrNode1, nil)
	if c != 200 || b["state"] != "CANCELLED" || b["reason"] != "cancelled" {
		t.Fatalf("cancel queued: %d %v", c, b)
	}
	if p := r.get(qid); p.State != model.PlCancelled || p.EndedAt == nil {
		t.Errorf("stored %+v", p)
	}
	// Twice is a 409 naming CANCELLED; a pass never launches it.
	if c, b = r.do("DELETE", "/v1/placements/"+qid, addrNode1, nil); c != 409 || !strings.Contains(b["error"].(string), "CANCELLED") {
		t.Errorf("second cancel: %d %v", c, b)
	}
	r.pl.deny = nil
	r.free(idOf(run))
	r.advance(time.Hour)
	r.pass()
	if got := r.l.ids(); len(got) != 1 {
		t.Errorf("a cancelled request launched: %v", got)
	}
	// tag:svc may cancel anyone's.
	r.pl.deny = func(model.Request) bool { return true }
	_, q2 := r.post(withWait(600))
	if c, _ := r.do("DELETE", "/v1/placements/"+idOf(q2), "198.51.100.20:1", nil); c != 200 {
		t.Errorf("svc cancel: %d", c)
	}
}

func TestQueueRestartResumesAndLaunchesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fcp.db")
	l := &qLauncher{}
	r1 := newQRigAt(t, path, l)
	r1.host("node-1", 1)
	r1.pl.deny = func(model.Request) bool { return true }
	_, b := r1.post(withWait(3600))
	id := idOf(b)
	if err := r1.st.Close(); err != nil {
		t.Fatal(err)
	}

	r2 := newQRigAt(t, path, l)
	r2.advance(2 * time.Minute)
	if p := r2.get(id); p.State != model.PlQueued || p.Queue == nil || p.Queue.Attempts != 1 {
		t.Fatalf("after reopen: %+v", p)
	}
	if st := r2.pass(); st.Launched != 1 {
		t.Fatalf("pass after restart: %+v", st)
	}
	r2.advance(2 * time.Minute)
	r2.pass()
	if got := l.ids(); !reflect.DeepEqual(got, []string{id}) {
		t.Fatalf("launches %v, want exactly one", got)
	}
}

func TestQueueStaleClaimAndConcurrentPassesLaunchOnce(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 30)
	r.pl.deny = func(model.Request) bool { return true }
	var ids []string
	for i := 0; i < 12; i++ {
		_, b := r.post(withWait(3600))
		ids = append(ids, idOf(b))
	}
	r.pl.deny = nil
	r.advance(2 * time.Minute)

	// Two passes that read the same row: only the first claim wins.
	qs, _ := r.srv.queueStore()
	stale := r.get(ids[0])
	if launched, tried := r.srv.attemptQueued(context.Background(), qs, stale, r.now()); !launched || !tried {
		t.Fatalf("first claim: launched=%v tried=%v", launched, tried)
	}
	if launched, tried := r.srv.attemptQueued(context.Background(), qs, stale, r.now()); launched || tried {
		t.Fatalf("a second pass on a stale copy ran: launched=%v tried=%v", launched, tried)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.pass() }()
	}
	wg.Wait()
	count := map[string]int{}
	for _, id := range r.l.ids() {
		count[id]++
	}
	for _, id := range ids {
		if count[id] != 1 || r.get(id).State != model.PlRunning {
			t.Errorf("placement %s launched %d times, state %s", id, count[id], r.get(id).State)
		}
	}
}

// A pass that is blocked in a launch must not delay Ticker.Once: lease expiry
// still runs on every tick, and no second pass starts while one is in flight.
func TestQueuePassNeverBlocksTick(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 3)
	r.pl.deny = func(model.Request) bool { return true }
	_, b := r.post(withWait(3600))
	id := idOf(b)
	r.pl.deny = nil
	// A lease that expires while the pass is blocked.
	ctx := context.Background()
	if err := r.st.CreatePlacement(ctx, model.Placement{
		PlacementID: "stale", Kind: "job", State: model.PlQueued,
		Request:  model.Request{Schema: model.SchemaRun, Kind: "job", Cmd: []string{"x"}, Holder: "h"},
		Decision: model.Decision{At: t0, Chosen: "node-1", Reason: "t"}, CreatedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.Acquire(ctx, "node-1", "stale", "h", "job-stale.scope", t0); err != nil {
		t.Fatal(err)
	}
	r.l.gate, r.l.entered = make(chan struct{}), make(chan struct{}, 4)
	r.advance(5 * time.Minute)

	var expired []model.Lease
	tk := &tick.Ticker{
		Store: r.st, Now: r.now, OnTick: r.srv.QueueTick,
		OnExpired: func(ls []model.Lease) { expired = append(expired, ls...) },
	}
	done := make(chan error, 1)
	go func() { done <- tk.Once(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Once: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ticker.Once blocked on the queue pass")
	}
	select {
	case <-r.l.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the queue pass never reached the launcher")
	}
	if len(expired) != 1 || expired[0].PlacementID != "stale" {
		t.Fatalf("lease expiry did not run on the tick: %v", expired)
	}
	// While the pass is blocked, further ticks start no second pass.
	for i := 0; i < 3; i++ {
		if err := tk.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.l.ids(); len(got) != 1 || got[0] != id {
		t.Fatalf("launches while blocked: %v", got)
	}
	close(r.l.gate)
	deadline := time.Now().Add(5 * time.Second)
	for r.srv.queueRunning.Load() || r.get(id).State != model.PlRunning {
		if time.Now().After(deadline) {
			t.Fatalf("pass did not finish: state %s", r.get(id).State)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestQueueFleetCountsQueued(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	r.pl.deny = func(model.Request) bool { return true }
	r.post(withWait(600))
	r.pl.deny = nil
	r.post(nil)
	code, doc := r.do("GET", "/v1/fleet", addrNode1, nil)
	if code != 200 {
		t.Fatalf("fleet %d %v", code, doc)
	}
	c := doc["counts"].(map[string]any)
	if c["placements_active"] != 2.0 || c["placements_queued"] != 1.0 {
		t.Errorf("counts %v", c)
	}
	// A GET never writes: the queued row is unchanged by reading it.
	ps, _ := r.st.Placements(context.Background(), []string{"QUEUED"}, 10)
	if len(ps) != 1 || ps[0].Queue.Attempts != 1 {
		t.Errorf("queued rows %+v", ps)
	}
}

// TestQueuePassBrakedKeepsAttempts: while more than half of the
// heartbeating agent hosts are silent, a pass makes no attempt and spends no
// retry, but a request past its deadline still times out; when the hosts come
// back, attempts resume.
func TestQueuePassBrakedKeepsAttempts(t *testing.T) {
	r := newQRig(t)
	ctx := context.Background()
	hids := []string{"node-1", "node-2", "node-3"}
	for _, h := range hids {
		r.host(h, 0) // no seats: every request queues
	}
	beat := func(hs ...string) {
		for _, h := range hs {
			if _, err := r.st.Renew(ctx, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: h, At: r.now(), Units: []agent.UnitState{}}, r.now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	beat(hids...)
	code, a := r.post(withWait(3600))
	_, short := r.post(withWait(100))
	if code != 202 {
		t.Fatalf("queue: %d %v", code, a)
	}
	id := idOf(a)
	before := r.get(id).Queue.Attempts

	r.advance(5 * time.Minute) // all three silent: past the lease TTL
	st := r.pass()
	if !st.Braked || st.Attempted != 0 || st.TimedOut != 1 {
		t.Fatalf("braked pass: %+v (no attempt, the short request still times out)", st)
	}
	if got := r.get(id).Queue.Attempts; got != before {
		t.Fatalf("the brake spent a retry: attempts %d -> %d", before, got)
	}
	if p := r.get(idOf(short)); p.State != model.PlFailed || p.Queue.EndedReason != "queue_timeout" {
		t.Fatalf("short request under the brake: %s", p.State)
	}

	beat("node-1") // 2 of 3 still silent: still braked
	if st := r.pass(); !st.Braked {
		t.Fatalf("2 of 3 silent must keep the brake: %+v", st)
	}
	beat("node-2") // 1 of 3 silent: released
	st = r.pass()
	if st.Braked || st.Attempted != 1 {
		t.Fatalf("released pass: %+v", st)
	}
	if got := r.get(id).Queue.Attempts; got != before+1 {
		t.Fatalf("after release one attempt is spent: %d -> %d", before, got)
	}
}
