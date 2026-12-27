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

// gLauncher records launch order; launch number refuseNth (1-based, 0 = none)
// comes back refused, and step runs on every launch (to advance the clock).
type gLauncher struct {
	mu        sync.Mutex
	order     []string
	stopped   []string
	refuseNth int
	step      func()
}

func (l *gLauncher) Launch(_ context.Context, _ model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	l.mu.Lock()
	l.order = append(l.order, spec.PlacementID)
	bad := l.refuseNth == len(l.order)
	l.mu.Unlock()
	if l.step != nil {
		l.step()
	}
	if bad {
		return agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: spec.Unit(), State: "refused", Reason: "test refusal"}, nil
	}
	return agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: spec.Unit(), State: "started"}, nil
}

func (l *gLauncher) Stop(_ context.Context, _ model.Host, kind, id string) error {
	l.mu.Lock()
	l.stopped = append(l.stopped, kind+"-"+id)
	l.mu.Unlock()
	return nil
}

func newGangRig(t *testing.T) (*qrig, *gLauncher) {
	t.Helper()
	r := newQRig(t)
	gl := &gLauncher{}
	r.srv.Launcher = gl
	r.h = r.srv.Handler()
	return r, gl
}

func gangReq(n int, mut func(i int, m map[string]any)) map[string]any {
	members := make([]map[string]any, n)
	for i := range members {
		members[i] = runReq(func(m map[string]any) {
			m["holder"] = "node-1/gang-sess"
			if mut != nil {
				mut(i, m)
			}
		})
	}
	return map[string]any{"schema": model.SchemaGang, "members": members}
}

func (r *qrig) leases() int {
	r.t.Helper()
	var n int
	if err := r.st.DB().QueryRow(`SELECT COUNT(*) FROM fleet_host_leases`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *qrig) placementCount() int {
	r.t.Helper()
	ps, err := r.st.Placements(context.Background(), nil, 500)
	if err != nil {
		r.t.Fatal(err)
	}
	return len(ps)
}

func gangMembers(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()
	raw, _ := m["members"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, x := range raw {
		out = append(out, x.(map[string]any))
	}
	return out
}

// TestGangAllRunning: three members across two hosts all run; workers launch
// before the orchestrator (member 0); every member carries the gang id.
func TestGangAllRunning(t *testing.T) {
	r, gl := newGangRig(t)
	r.host("node-1", 2)
	r.host("node-2", 1)
	code, m := r.do("POST", "/v1/gang", addrNode1, gangReq(3, nil))
	if code != 201 || m["state"] != GangRunning {
		t.Fatalf("code %d state %v reason %v, want 201 RUNNING", code, m["state"], m["reason"])
	}
	gid, _ := m["gang_id"].(string)
	if !strings.HasPrefix(gid, "gang-") {
		t.Fatalf("gang_id %q", gid)
	}
	ms := gangMembers(t, m)
	if len(ms) != 3 {
		t.Fatalf("%d members in reply", len(ms))
	}
	ids := make([]string, 3)
	for i, mm := range ms {
		ids[i] = mm["placement_id"].(string)
		if mm["state"] != model.PlRunning {
			t.Fatalf("member %d state %v", i, mm["state"])
		}
		req := mm["request"].(map[string]any)
		if req["gang"] != gid || int(req["gang_member"].(float64)) != i {
			t.Fatalf("member %d request gang %v/%v, want %s/%d", i, req["gang"], req["gang_member"], gid, i)
		}
	}
	if len(gl.order) != 3 || gl.order[0] != ids[1] || gl.order[1] != ids[2] || gl.order[2] != ids[0] {
		t.Fatalf("launch order %v, want workers %s %s then orchestrator %s", gl.order, ids[1], ids[2], ids[0])
	}
	if r.leases() != 3 {
		t.Fatalf("%d leases, want 3", r.leases())
	}
	// GET shows the gang on a member.
	p := r.get(ids[0])
	if p.Request.Gang != gid || p.Request.GangMember != 0 {
		t.Fatalf("stored member 0 gang %q/%d", p.Request.Gang, p.Request.GangMember)
	}
}

// TestGangRefusedNoCapacity: three members, two seats in the fleet. The
// decision counts seats as members are placed, so the gang is refused before
// anything is recorded, leased or launched.
func TestGangRefusedNoCapacity(t *testing.T) {
	r, gl := newGangRig(t)
	r.host("node-1", 1)
	r.host("node-2", 1)
	code, m := r.do("POST", "/v1/gang", addrNode1, gangReq(3, nil))
	if code != 409 || m["state"] != GangRefused {
		t.Fatalf("code %d state %v, want 409 REFUSED", code, m["state"])
	}
	ref, _ := m["refused"].([]any)
	if len(ref) != 1 || int(ref[0].(map[string]any)["member"].(float64)) != 2 {
		t.Fatalf("refused %v, want member 2 only", ref)
	}
	if n := r.placementCount(); n != 0 {
		t.Fatalf("%d placements recorded for a refused gang, want 0", n)
	}
	if r.leases() != 0 || len(gl.order) != 0 {
		t.Fatalf("leases %d launches %v, want none", r.leases(), gl.order)
	}
}

// TestGangAcquireRaceFailsWhole: the decision chose a host whose seat is gone
// at acquire (the placer is forced past the seat count), so AcquireGang rolls
// back: no member holds a seat, every row is FAILED, nothing launched.
func TestGangAcquireRaceFailsWhole(t *testing.T) {
	r, gl := newGangRig(t)
	r.host("node-1", 1)
	r.pl.force = "node-1"
	code, m := r.do("POST", "/v1/gang", addrNode1, gangReq(2, nil))
	if code != 409 || m["state"] != GangFailed || !strings.Contains(m["reason"].(string), "no free seat at acquire") {
		t.Fatalf("code %d state %v reason %v, want 409 FAILED no free seat", code, m["state"], m["reason"])
	}
	for i, mm := range gangMembers(t, m) {
		if mm["state"] != model.PlFailed {
			t.Fatalf("member %d state %v, want FAILED", i, mm["state"])
		}
	}
	if r.leases() != 0 || len(gl.order) != 0 {
		t.Fatalf("leases %d launches %v, want none", r.leases(), gl.order)
	}
}

// TestGangWorkerFailureCancelsRest: member 2 (the second worker launched) is
// refused, so the orchestrator is never launched and its seat is released;
// member 1, already running, is left running (no Stop).
func TestGangWorkerFailureCancelsRest(t *testing.T) {
	r, gl := newGangRig(t)
	r.host("node-1", 4)
	gl.refuseNth = 2 // launch order is 1, 2, 0: the second launch is member 2
	code, m := r.do("POST", "/v1/gang", addrNode1, gangReq(3, nil))
	if code != 202 || m["state"] != GangPartial {
		t.Fatalf("code %d state %v reason %v, want 202 PARTIAL", code, m["state"], m["reason"])
	}
	ms := gangMembers(t, m)
	want := []string{model.PlCancelled, model.PlRunning, model.PlFailed}
	for i, mm := range ms {
		if mm["state"] != want[i] {
			t.Fatalf("member %d state %v, want %s", i, mm["state"], want[i])
		}
	}
	if len(gl.order) != 2 {
		t.Fatalf("launches %v, want exactly the two workers", gl.order)
	}
	if len(gl.stopped) != 0 {
		t.Fatalf("stopped %v: a running member must never be stopped", gl.stopped)
	}
	if r.leases() != 1 {
		t.Fatalf("%d leases, want 1 (the running worker)", r.leases())
	}
}

// TestGangFirstLaunchFails: the first worker is refused: nothing runs, the
// rest are cancelled, the gang is FAILED (422) and no seat stays held.
func TestGangFirstLaunchFails(t *testing.T) {
	r, gl := newGangRig(t)
	r.host("node-1", 4)
	gl.refuseNth = 1
	code, m := r.do("POST", "/v1/gang", addrNode1, gangReq(3, nil))
	if code != 422 || m["state"] != GangFailed {
		t.Fatalf("code %d state %v reason %v, want 422 FAILED", code, m["state"], m["reason"])
	}
	want := []string{model.PlCancelled, model.PlFailed, model.PlCancelled}
	for i, mm := range gangMembers(t, m) {
		if mm["state"] != want[i] {
			t.Fatalf("member %d state %v, want %s", i, mm["state"], want[i])
		}
	}
	if len(gl.order) != 1 || r.leases() != 0 {
		t.Fatalf("launches %v leases %d, want 1 launch and 0 leases", gl.order, r.leases())
	}
}

// TestGangLaunchBudget: each launch takes 60s, so by the orchestrator the
// gang is past its lease-TTL budget: the orchestrator is cancelled, not
// launched into a seat whose lease may have expired.
func TestGangLaunchBudget(t *testing.T) {
	r, gl := newGangRig(t)
	r.host("node-1", 4)
	gl.step = func() { r.advance(60 * time.Second) }
	code, m := r.do("POST", "/v1/gang", addrNode1, gangReq(3, nil))
	if code != 202 || m["state"] != GangPartial || !strings.Contains(m["reason"].(string), "budget before member 0") {
		t.Fatalf("code %d state %v reason %v, want 202 PARTIAL budget before member 0", code, m["state"], m["reason"])
	}
	want := []string{model.PlCancelled, model.PlRunning, model.PlRunning}
	for i, mm := range gangMembers(t, m) {
		if mm["state"] != want[i] {
			t.Fatalf("member %d state %v, want %s", i, mm["state"], want[i])
		}
	}
	if len(gl.order) != 2 {
		t.Fatalf("launches %v, want the two workers only", gl.order)
	}
}

// TestGangValidation: refusals that record nothing.
func TestGangValidation(t *testing.T) {
	r, gl := newGangRig(t)
	r.host("node-1", 8)
	cases := []struct {
		name string
		body any
		addr string
		code int
		msg  string
	}{
		{"schema", map[string]any{"schema": model.SchemaRun, "members": gangReq(2, nil)["members"]}, addrNode1, 400, "schema must be"},
		{"one member", gangReq(1, nil), addrNode1, 400, "2..16 members"},
		{"seventeen", gangReq(17, nil), addrNode1, 400, "2..16 members"},
		{"max_wait_s", gangReq(2, func(i int, m map[string]any) { m["max_wait_s"] = 60 }), addrNode1, 400, "member 0: max_wait_s"},
		{"dry_run", gangReq(2, func(i int, m map[string]any) {
			if i == 1 {
				m["dry_run"] = true
			}
		}), addrNode1, 400, "member 1: max_wait_s, not_before and dry_run"},
		{"bad member", gangReq(2, func(i int, m map[string]any) {
			if i == 1 {
				m["cmd"] = []string{}
			}
		}), addrNode1, 400, "member 1: cmd is empty"},
		{"client gang field", gangReq(2, func(i int, m map[string]any) { m["gang"] = "gang-x" }), addrNode1, 400, "set by the controller"},
		{"same lock_repo", gangReq(2, func(i int, m map[string]any) { m["kind"] = "job"; m["lock_repo"] = "example-repo" }), addrNode1, 400, "both take lock:repo:example-repo"},
		{"mobile", gangReq(2, nil), addrMobile, 403, "may not place work"},
	}
	for _, c := range cases {
		code, m := r.do("POST", "/v1/gang", c.addr, c.body)
		msg, _ := m["error"].(string)
		if code != c.code || !strings.Contains(msg, c.msg) {
			t.Errorf("%s: code %d msg %q, want %d containing %q", c.name, code, msg, c.code, c.msg)
		}
	}
	if n := r.placementCount(); n != 0 || len(gl.order) != 0 {
		t.Fatalf("validation recorded %d placements and launched %v, want none", n, gl.order)
	}
	// POST /v1/run refuses a client-set gang too.
	code, m := r.post(func(m map[string]any) { m["gang_member"] = 3 })
	if code != 400 || !strings.Contains(m["error"].(string), "set by the controller") {
		t.Fatalf("/v1/run with gang_member: %d %v", code, m)
	}
}

// TestGangSelfScopeOverlap: two members of different holders claiming one
// write scope would refuse each other, so the gang is refused at validation.
func TestGangSelfScopeOverlap(t *testing.T) {
	r, _ := newGangRig(t)
	r.host("node-1", 8)
	body := gangReq(2, func(i int, m map[string]any) {
		m["holder"] = []string{"node-1/a", "node-1/b"}[i]
		m["scope"] = []string{"/data/work/repo"}
	})
	code, m := r.do("POST", "/v1/gang", addrNode1, body)
	if code != 400 || !strings.Contains(m["error"].(string), "overlaps member 0") {
		t.Fatalf("code %d %v, want 400 overlaps member 0", code, m)
	}
}
