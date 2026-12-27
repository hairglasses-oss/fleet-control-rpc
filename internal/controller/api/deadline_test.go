package api

import (
	"context"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
)

// dlLauncher reports the RuntimeMaxSec its launch used in the argv, as the
// real agent does, so ScopeCeiling reads it back.
type dlLauncher struct{ *ladderLauncher }

func (l dlLauncher) Launch(ctx context.Context, h model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	res, err := l.ladderLauncher.Launch(ctx, h, spec)
	max := int(agent.ScopeRuntimeMax / time.Second)
	if spec.RuntimeMaxS > 0 {
		max = spec.RuntimeMaxS
	}
	res.Argv = []string{"systemd-run", "--scope", "-p", "RuntimeMaxSec=" + strconv.Itoa(max)}
	return res, err
}

func deadlineRig(t *testing.T, enforce bool) (*qrig, *ladderLauncher) {
	t.Helper()
	r, ll := stopRig(t, alwaysConfirmed)
	r.srv.Launcher = dlLauncher{ll}
	r.srv.SessionDeadline = enforce
	return r, ll
}

func (r *qrig) renew(remote, id string, body any) (int, map[string]any) {
	r.t.Helper()
	return r.do("POST", "/v1/placements/"+id+"/renew", remote, body)
}

func deadlineOf(t *testing.T, b map[string]any) map[string]any {
	t.Helper()
	d, ok := b["deadline"].(map[string]any)
	if !ok {
		t.Fatalf("no deadline block: %v", b)
	}
	return d
}

func mustTime(t *testing.T, v any) time.Time {
	t.Helper()
	s, _ := v.(string)
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("time %v: %v", v, err)
	}
	return at
}

// Off (the default): agents launch with the 12h30m backstop, so the default
// 12 h deadline already sits at the ceiling less the margin and a renewal is
// a 409 naming the ceiling. The deadline block is shown, never enforced.
func TestRenewWithoutEnforcementHasNoRoom(t *testing.T) {
	r, _ := deadlineRig(t, false)
	id := r.runPlacement(nil)
	if n := len(r.l.specs); n != 1 || r.l.specs[0].RuntimeMaxS != 0 {
		t.Fatalf("enforcement off must not raise the agent backstop: %+v", r.l.specs)
	}
	code, b := r.do("GET", "/v1/placements/"+id, addrNode1, nil)
	if code != 200 {
		t.Fatalf("get %d %v", code, b)
	}
	d := deadlineOf(t, b)
	if !mustTime(t, d["at"]).Equal(t0.Add(12*time.Hour)) || d["renewed"] != false || d["past"] != false || d["enforced"] != false ||
		!mustTime(t, d["ceiling"]).Equal(t0.Add(agent.ScopeRuntimeMax)) {
		t.Fatalf("deadline %v", d)
	}
	code, e := r.renew(addrNode1, id, map[string]any{"for_s": 3600})
	if code != 409 || !strings.Contains(e["error"].(string), "hard ceiling") {
		t.Fatalf("renew: %d %v", code, e)
	}
}

// On: agents launch with the 72 h backstop; a renewal moves the deadline to
// now + for_s, never backwards, capped at the ceiling less 30 min.
func TestRenewWithEnforcement(t *testing.T) {
	r, _ := deadlineRig(t, true)
	id := r.runPlacement(nil)
	if r.l.specs[0].RuntimeMaxS != int(agent.AgentRuntimeCeiling/time.Second) {
		t.Fatalf("agent backstop %d", r.l.specs[0].RuntimeMaxS)
	}
	r.advance(11 * time.Hour)
	code, b := r.renew(addrNode1, id, map[string]any{"for_s": 4 * 3600})
	if code != 200 {
		t.Fatalf("renew %d %v", code, b)
	}
	d := deadlineOf(t, b)
	if !mustTime(t, d["at"]).Equal(t0.Add(15*time.Hour)) || d["renewed"] != true || d["enforced"] != true || b["capped"] != nil {
		t.Fatalf("deadline %v capped %v", d, b["capped"])
	}
	if p := r.get(id); p.DeadlineAt == nil || !p.DeadlineAt.Equal(t0.Add(15*time.Hour)) {
		t.Fatalf("stored %v", p.DeadlineAt)
	}
	// A shorter renewal would move it earlier: refused.
	if code, e := r.renew(addrNode1, id, map[string]any{"for_s": 3600}); code != 409 || !strings.Contains(e["error"].(string), "cannot be extended") {
		t.Fatalf("shorter renew: %d %v", code, e)
	}
	// The maximum is capped at the ceiling less the margin.
	code, b = r.renew(addrNode1, id, map[string]any{"for_s": model.MaxRenewS})
	if code != 200 || !strings.Contains(b["capped"].(string), "hard ceiling") {
		t.Fatalf("max renew %d %v", code, b)
	}
	if at := mustTime(t, deadlineOf(t, b)["at"]); !at.Equal(t0.Add(agent.AgentRuntimeCeiling - model.SessionDeadlineMargin)) {
		t.Fatalf("capped at %s", at)
	}
	if code, _ := r.renew(addrNode1, id, map[string]any{"for_s": model.MaxRenewS}); code != 409 {
		t.Fatalf("renew past the cap: %d", code)
	}
}

// An open maintenance window on the host caps a renewal at its start less 30 min.
func TestRenewCappedByMaintenance(t *testing.T) {
	r, _ := deadlineRig(t, true)
	id := r.runPlacement(nil)
	start := t0.Add(20 * time.Hour)
	if err := r.st.AddMaintenance(context.Background(), model.MaintenanceWindow{
		ID: "mw-1", Hid: "node-1", Start: start, End: start.Add(time.Hour), Reason: "kernel", DrainLeadS: 1800,
		CreatedBy: "unraid", CreatedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	code, b := r.renew(addrNode1, id, map[string]any{"for_s": 24 * 3600})
	if code != 200 || !strings.Contains(b["capped"].(string), "maintenance window mw-1") {
		t.Fatalf("renew %d %v", code, b)
	}
	if at := mustTime(t, deadlineOf(t, b)["at"]); !at.Equal(start.Add(-model.SessionDeadlineMargin)) {
		t.Fatalf("at %s", at)
	}
}

func TestRenewRefusals(t *testing.T) {
	r, _ := deadlineRig(t, true)
	id := r.runPlacement(nil)
	job := r.runPlacement(func(m map[string]any) { m["kind"] = "job" })
	for _, tc := range []struct {
		remote, id string
		body       any
		code       int
		want       string
	}{
		{addrMobile, id, map[string]any{"for_s": 600}, 403, "may not renew"},
		{addrNode2, id, map[string]any{"for_s": 600}, 403, "did not place"},
		{addrNode1, id, nil, 400, "bad json"},
		{addrNode1, id, map[string]any{"for_s": 59}, 400, "for_s must be"},
		{addrNode1, id, map[string]any{"for_s": model.MaxRenewS + 1}, 400, "for_s must be"},
		{addrNode1, id, map[string]any{"for_s": 600, "x": 1}, 400, "bad json"},
		{addrNode1, job, map[string]any{"for_s": 600}, 409, "only an agent session"},
		{addrNode1, "pl-none", map[string]any{"for_s": 600}, 404, ""},
	} {
		code, e := r.renew(tc.remote, tc.id, tc.body)
		if code != tc.code || (tc.want != "" && !strings.Contains(e["error"].(string), tc.want)) {
			t.Errorf("%s %v: %d %v, want %d %q", tc.remote, tc.body, code, e, tc.code, tc.want)
		}
	}
	// A job carries no deadline block.
	if _, b := r.do("GET", "/v1/placements/"+job, addrNode1, nil); b["deadline"] != nil {
		t.Fatalf("job deadline %v", b["deadline"])
	}
}

// The pass: nothing while off; on, it stops only RUNNING agents past their
// deadline, at most the cap per pass, never one that already has a stop.
func TestDeadlinePass(t *testing.T) {
	r, ll := deadlineRig(t, false)
	r.host("node-2", 4)
	var ids []string
	for i := 0; i < 4; i++ {
		ids = append(ids, r.runPlacement(nil))
	}
	job := r.runPlacement(func(m map[string]any) { m["kind"] = "job" })
	r.advance(12*time.Hour + time.Minute)

	// The flag gates the tick (TestDeadlineTickGatedByFlag); the pass itself
	// is driven directly here so its cap and filters are tested on their own.
	r.srv.deadlinePass(context.Background())
	r.srv.WaitStops()
	if ll.nCalls() != 3 {
		t.Fatalf("direct pass with cap 3: %d ladders", ll.nCalls())
	}
	if got := r.srv.dlStops.snapshot(); got["begun"] != 3 || got["capped"] != 1 {
		t.Fatalf("counters %v", got)
	}
	stopped := 0
	for _, id := range ids {
		if p := r.get(id); p.State == model.PlCancelled && p.Stop != nil && p.Stop.RequestedBy == model.SessionDeadlineRequester {
			stopped++
		}
	}
	if stopped != 3 {
		t.Fatalf("stopped %d of 4", stopped)
	}
	if p := r.get(job); p.State != model.PlRunning || p.Stop != nil {
		t.Fatalf("job touched: %s", p.State)
	}
	// The next pass takes the one left over.
	r.srv.deadlinePass(context.Background())
	r.srv.WaitStops()
	if ll.nCalls() != 4 {
		t.Fatalf("second pass: %d ladders", ll.nCalls())
	}
	// Nothing left: a further pass begins nothing.
	r.srv.deadlinePass(context.Background())
	r.srv.WaitStops()
	if ll.nCalls() != 4 {
		t.Fatalf("third pass: %d ladders", ll.nCalls())
	}
}

// The tick runs a pass only with SessionDeadline on.
func TestDeadlineTickGatedByFlag(t *testing.T) {
	r, ll := deadlineRig(t, false)
	id := r.runPlacement(nil)
	r.advance(13 * time.Hour)
	r.srv.SessionDeadlineTick(context.Background())
	time.Sleep(50 * time.Millisecond)
	r.srv.WaitStops()
	if ll.nCalls() != 0 || r.get(id).State != model.PlRunning {
		t.Fatal("tick acted with enforcement off")
	}
	r.srv.SessionDeadline = true
	r.srv.SessionDeadlineTick(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for ll.nCalls() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if sb := r.waitStop(id); sb.State != model.StopConfirmed || !strings.Contains(sb.Reason, "session deadline") {
		t.Fatalf("stop %+v", sb)
	}
}

// A renewed session is not stopped; an unproven earlier stop is never retried.
func TestDeadlinePassHonoursRenewalAndStopBlocks(t *testing.T) {
	r, ll := deadlineRig(t, true)
	renewed := r.runPlacement(nil)
	unproven := r.runPlacement(nil)
	r.advance(11 * time.Hour)
	if code, b := r.renew(addrNode1, renewed, map[string]any{"for_s": 6 * 3600}); code != 200 {
		t.Fatalf("renew %d %v", code, b)
	}
	ll.fn = func(context.Context, int) (model.StopReply, error) { return unknownReply("still populated"), nil }
	if code, b := r.stop(addrNode1, unproven, nil); code != 202 {
		t.Fatalf("stop %d %v", code, b)
	}
	if sb := r.waitStop(unproven); sb.State != model.StopUnknown {
		t.Fatalf("manual stop %+v", sb)
	}
	// An unresolved stop cannot be renewed away (it would clear the alert).
	if code, e := r.renew(addrNode1, unproven, map[string]any{"for_s": 6 * 3600}); code != 409 || !strings.Contains(e["error"].(string), "carries a stop") {
		t.Fatalf("renew of an unresolved stop: %d %v", code, e)
	}
	r.advance(2 * time.Hour) // 13 h: unproven is overdue, renewed is not
	n := ll.nCalls()
	r.srv.deadlinePass(context.Background())
	r.srv.WaitStops()
	if ll.nCalls() != n {
		t.Fatalf("pass began %d ladders, want 0", ll.nCalls()-n)
	}
	if past, err := r.srv.pastDeadline(context.Background(), r.now()); err != nil || past != 1 {
		t.Fatalf("past deadline %d %v", past, err)
	}
}

func TestDeadlineMetrics(t *testing.T) {
	r, _ := deadlineRig(t, false)
	r.runPlacement(nil)
	r.advance(12 * time.Hour)
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.RemoteAddr = addrNode1
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	body, _ := io.ReadAll(w.Body)
	for _, want := range []string{
		"fleet_sessions_past_deadline 1\n",
		`fleet_session_deadline_stops_total{outcome="begun"} 0`,
		`fleet_session_deadline_stops_total{outcome="capped"} 0`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics lack %q (%d)", want, w.Code)
		}
	}
}

func TestDeadlineOutcomeVocabulary(t *testing.T) {
	if strings.Join(accounting.SessionDeadlineOutcomes, ",") != strings.Join(model.SessionDeadlineOutcomes, ",") {
		t.Fatalf("accounting %v != model %v", accounting.SessionDeadlineOutcomes, model.SessionDeadlineOutcomes)
	}
}

// hookStore runs hook inside Host, the read the pass makes between listing a
// placement and recording its stop.
type hookStore struct {
	*store.Store
	hook func()
}

func (h hookStore) Host(ctx context.Context, hid string) (model.Host, error) {
	if h.hook != nil {
		h.hook()
	}
	return h.Store.Host(ctx, hid)
}

// A renewal that lands after the pass listed the placement wins: the stop is
// re-checked in the store's transaction and skipped.
func TestDeadlinePassLosesToLateRenewal(t *testing.T) {
	r, ll := deadlineRig(t, true)
	id := r.runPlacement(nil)
	r.advance(12*time.Hour + time.Minute)
	renewed := false
	r.srv.Store = hookStore{Store: r.st, hook: func() {
		if !renewed {
			renewed = true
			cur := t0.Add(12 * time.Hour)
			if err := r.st.RenewDeadline(context.Background(), id, cur.Add(4*time.Hour), cur); err != nil {
				t.Errorf("renew: %v", err)
			}
		}
	}}
	r.srv.deadlinePass(context.Background())
	r.srv.WaitStops()
	if !renewed || ll.nCalls() != 0 {
		t.Fatalf("renewed %v, ladders %d", renewed, ll.nCalls())
	}
	if p := r.get(id); p.State != model.PlRunning || p.Stop != nil {
		t.Fatalf("renewed session touched: %s %+v", p.State, p.Stop)
	}
	if got := r.srv.dlStops.snapshot(); got["begun"] != 0 || got["error"] != 0 {
		t.Fatalf("counters %v", got)
	}
}

// An operator stop that lands after the list is not doubled by the pass.
func TestDeadlinePassLosesToLateOperatorStop(t *testing.T) {
	r, ll := deadlineRig(t, true)
	id := r.runPlacement(nil)
	r.advance(12*time.Hour + time.Minute)
	ll.gate = make(chan struct{})
	stopped := false
	r.srv.Store = hookStore{Store: r.st, hook: func() {
		if !stopped {
			stopped = true
			sb := model.StopBlock{State: model.StopRequested, GraceS: 60, RequestedBy: "studio-host", RequestedAt: r.now(), DeadlineAt: r.now().Add(2 * time.Minute)}
			if err := r.st.BeginStop(context.Background(), id, sb, r.now()); err != nil {
				t.Errorf("operator stop: %v", err)
			}
		}
	}}
	r.srv.deadlinePass(context.Background())
	close(ll.gate)
	r.srv.WaitStops()
	if ll.nCalls() != 0 {
		t.Fatalf("pass began %d ladders over an operator stop", ll.nCalls())
	}
	if p := r.get(id); p.Stop == nil || p.Stop.RequestedBy != "studio-host" {
		t.Fatalf("stop block %+v", p.Stop)
	}
}

// The cap bounds deadline stops in flight across passes, not per pass.
func TestDeadlineInFlightCap(t *testing.T) {
	r, ll := deadlineRig(t, true)
	r.host("node-2", 4)
	for i := 0; i < 5; i++ {
		r.runPlacement(nil)
	}
	r.advance(12*time.Hour + time.Minute)
	ll.gate = make(chan struct{})
	r.srv.deadlinePass(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for ll.nCalls() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ll.nCalls() != 3 {
		t.Fatalf("first pass: %d ladders", ll.nCalls())
	}
	r.srv.deadlinePass(context.Background()) // 3 still in flight: begins none
	time.Sleep(50 * time.Millisecond)
	if ll.nCalls() != 3 {
		t.Fatalf("second pass with 3 in flight began %d more", ll.nCalls()-3)
	}
	if got := r.srv.dlStops.snapshot(); got["begun"] != 3 || got["capped"] != 2+2 {
		t.Fatalf("counters %v", got)
	}
	close(ll.gate)
	r.srv.WaitStops()
	r.srv.deadlinePass(context.Background())
	r.srv.WaitStops()
	if ll.nCalls() != 5 {
		t.Fatalf("after the first stops settled: %d ladders", ll.nCalls())
	}
}
