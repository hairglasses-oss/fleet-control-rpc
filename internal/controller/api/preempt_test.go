package api

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// pLauncher starts every unit and answers the stop ladder with verdict.
type pLauncher struct {
	mu      sync.Mutex
	verdict string
	ladders []string
}

func (l *pLauncher) Launch(_ context.Context, _ model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	return agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: spec.Unit(), State: "started"}, nil
}

func (l *pLauncher) Stop(context.Context, model.Host, string, string) error { return nil }

func (l *pLauncher) StopLadder(_ context.Context, _ model.Host, _, id string, _ time.Duration) (model.StopReply, error) {
	l.mu.Lock()
	l.ladders = append(l.ladders, id)
	v := l.verdict
	l.mu.Unlock()
	return model.StopReply{Mode: model.StopModeLadder, Result: agent.StopResult{Verdict: v, Reason: "test ladder " + v}}, nil
}

func (l *pLauncher) calls() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ladders...)
}

func newPreemptRig(t *testing.T, on bool) (*qrig, *pLauncher) {
	t.Helper()
	r := newQRig(t)
	pl := &pLauncher{verdict: agent.StopConfirmed}
	r.srv.Launcher = pl
	r.srv.Preempt = on
	r.h = r.srv.Handler()
	return r, pl
}

// runVictim places a running job (preemptible unless told otherwise).
func (r *qrig) runVictim(mut func(m map[string]any)) string {
	r.t.Helper()
	code, m := r.post(func(m map[string]any) {
		m["kind"], m["preemptible"], m["priority"] = "job", true, 0
		if mut != nil {
			mut(m)
		}
	})
	if code != 201 {
		r.t.Fatalf("victim: %d %v", code, m)
	}
	return idOf(m)
}

// queueRequester posts a queueable agent request that misses on seats.
func (r *qrig) queueRequester(priority int) string {
	r.t.Helper()
	code, m := r.post(withWait(3600, func(m map[string]any) { m["priority"] = priority }))
	if code != 202 {
		r.t.Fatalf("requester: %d %v", code, m)
	}
	return idOf(m)
}

func (r *qrig) passAndSettle() QueuePassStats {
	st := r.pass()
	r.srv.WaitStops()
	return st
}

func (r *qrig) requeueOf(victim string) *model.Placement {
	r.t.Helper()
	ps, err := r.st.Placements(context.Background(), []string{model.PlQueued}, 500)
	if err != nil {
		r.t.Fatal(err)
	}
	for i := range ps {
		if ps[i].Request.RequeueOf == victim {
			return &ps[i]
		}
	}
	return nil
}

// TestPreemptStopsLowPriorityJob: the whole path. The queued requester misses
// on seats, the pass stops the job through the ladder, the job ends PREEMPTED
// with a preempted ledger row and is requeued, and the requester launches on
// the next pass ahead of the requeued job.
func TestPreemptStopsLowPriorityJob(t *testing.T) {
	r, pl := newPreemptRig(t, true)
	r.host("node-1", 1)
	victim := r.runVictim(nil)
	r.advance(20 * time.Minute)
	req := r.queueRequester(50)
	r.advance(2 * time.Minute)

	st := r.passAndSettle()
	if st.Preempted != 1 {
		t.Fatalf("pass preempted %d, want 1", st.Preempted)
	}
	if c := pl.calls(); len(c) != 1 || c[0] != victim {
		t.Fatalf("ladder calls %v, want [%s]", c, victim)
	}
	v := r.get(victim)
	if v.State != model.PlPreempted || v.Stop == nil || v.Stop.State != model.StopConfirmed || v.Stop.PreemptedBy != req {
		t.Fatalf("victim state %s stop %+v, want PREEMPTED with a CONFIRMED stop preempted_by %s", v.State, v.Stop, req)
	}
	rows, err := r.st.Ledger(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.PlacementID == victim {
			found = row.Preempted && row.PreemptedBy != nil && *row.PreemptedBy == req
		}
	}
	if !found {
		t.Fatalf("no preempted ledger row for %s naming %s", victim, req)
	}
	rq := r.requeueOf(victim)
	if rq == nil || rq.Request.MaxWaitS != model.PreemptRequeueWait || rq.Request.Priority != 0 || rq.Queue.Attempts != 0 {
		t.Fatalf("requeue of %s: %+v", victim, rq)
	}
	p := r.get(req)
	if p.Queue == nil || p.Queue.Preempting != victim || p.Queue.NextAttemptAt.After(r.now()) {
		t.Fatalf("requester queue %+v, want preempting %s and due now", p.Queue, victim)
	}

	st = r.passAndSettle()
	if r.get(req).State != model.PlRunning {
		t.Fatalf("requester state %s after the seat freed, want RUNNING (pass %+v)", r.get(req).State, st)
	}
	if got := r.requeueOf(victim); got == nil || got.State != model.PlQueued {
		t.Fatalf("requeued job should still be waiting behind the requester: %+v", got)
	}
}

// TestPreemptOffByDefault: the same setup with the flag off stops nothing.
func TestPreemptOffByDefault(t *testing.T) {
	r, pl := newPreemptRig(t, false)
	r.host("node-1", 1)
	victim := r.runVictim(nil)
	r.advance(20 * time.Minute)
	r.queueRequester(100)
	r.advance(2 * time.Minute)
	if st := r.passAndSettle(); st.Preempted != 0 || len(pl.calls()) != 0 {
		t.Fatalf("flag off: preempted %d ladder %v, want none", st.Preempted, pl.calls())
	}
	if r.get(victim).State != model.PlRunning {
		t.Fatalf("victim state %s, want RUNNING", r.get(victim).State)
	}
}

// TestPreemptRefusesIneligible: each victim rule refuses on its own.
func TestPreemptRefusesIneligible(t *testing.T) {
	cases := []struct {
		name     string
		victim   func(m map[string]any)
		age      time.Duration
		priority int
	}{
		{"priority gap under 10", func(m map[string]any) { m["priority"] = 41 }, 20 * time.Minute, 50},
		{"not preemptible", func(m map[string]any) { m["preemptible"] = false }, 20 * time.Minute, 50},
		{"inside the exemption", nil, 5 * time.Minute, 50},
		{"an agent, not a job", func(m map[string]any) { m["kind"] = "agent" }, 20 * time.Minute, 50},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, pl := newPreemptRig(t, true)
			r.host("node-1", 1)
			victim := r.runVictim(c.victim)
			r.advance(c.age - 2*time.Minute)
			r.queueRequester(c.priority)
			r.advance(2 * time.Minute)
			if st := r.passAndSettle(); st.Preempted != 0 || len(pl.calls()) != 0 {
				t.Fatalf("preempted %d ladder %v, want none", st.Preempted, pl.calls())
			}
			if r.get(victim).State != model.PlRunning {
				t.Fatalf("victim %s, want RUNNING", r.get(victim).State)
			}
		})
	}
}

// TestPreemptCapOnePerPass: two requesters, two victims: one stop per pass.
func TestPreemptCapOnePerPass(t *testing.T) {
	r, pl := newPreemptRig(t, true)
	r.host("node-1", 1)
	r.host("node-2", 1)
	r.runVictim(nil)
	r.runVictim(nil)
	r.advance(20 * time.Minute)
	r.queueRequester(50)
	r.queueRequester(50)
	r.advance(2 * time.Minute)
	if st := r.passAndSettle(); st.Preempted != 1 || len(pl.calls()) != 1 {
		t.Fatalf("first pass preempted %d ladder %v, want exactly 1", st.Preempted, pl.calls())
	}
}

// TestPreemptUnprovenStopNotRetried: a stop the host cannot prove leaves the
// job running, settles nothing, and that job is never stopped again.
func TestPreemptUnprovenStopNotRetried(t *testing.T) {
	r, pl := newPreemptRig(t, true)
	pl.verdict = agent.StopUnknown
	r.host("node-1", 1)
	victim := r.runVictim(nil)
	r.advance(20 * time.Minute)
	r.queueRequester(50)
	r.advance(2 * time.Minute)
	r.passAndSettle()
	if v := r.get(victim); v.State != model.PlRunning || v.Stop == nil || v.Stop.State != model.StopUnknown {
		t.Fatalf("victim %s stop %+v, want RUNNING with an UNKNOWN stop", v.State, v.Stop)
	}
	if r.requeueOf(victim) != nil {
		t.Fatal("an unproven stop requeued the job")
	}
	r.advance(10 * time.Minute)
	r.passAndSettle()
	if c := pl.calls(); len(c) != 1 {
		t.Fatalf("ladder calls %v, want the one unproven stop only", c)
	}
}

// TestSeatOnlyHosts: a host counts only when seats is its cause and its only
// reason; a full host that also fails the later pressure check is not one.
func TestSeatOnlyHosts(t *testing.T) {
	dec := model.Decision{Candidates: []model.Candidate{
		{Hid: "full", Cause: "seats", Reasons: []string{"no free seat"}},
		{Hid: "full-and-hot", Cause: "seats", Reasons: []string{"no free seat", "host pressure: load per cpu 2.10 >= 1.50"}},
		{Hid: "unverified", Cause: "receipt", Reasons: []string{"unverified", "no free seat"}},
		{Hid: "free", Eligible: true},
	}}
	got := seatOnlyHosts(dec)
	if len(got) != 1 || !got["full"] {
		t.Fatalf("seatOnlyHosts = %v, want only full", got)
	}
}

// TestPriorityValidation: priority is 0..100 and requeue_of is controller-set.
func TestPriorityValidation(t *testing.T) {
	r, _ := newPreemptRig(t, true)
	r.host("node-1", 1)
	for _, c := range []struct {
		mut func(m map[string]any)
		msg string
	}{
		{func(m map[string]any) { m["priority"] = 101 }, "priority must be 0..100"},
		{func(m map[string]any) { m["priority"] = -1 }, "priority must be 0..100"},
		{func(m map[string]any) { m["requeue_of"] = "01X" }, "requeue_of is set by the controller"},
	} {
		code, m := r.post(c.mut)
		if msg, _ := m["error"].(string); code != 400 || !strings.Contains(msg, c.msg) {
			t.Errorf("code %d %v, want 400 %q", code, m, c.msg)
		}
	}
}
