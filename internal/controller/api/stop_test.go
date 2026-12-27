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

type ladderCall struct {
	Hid, Kind, ID string
	Grace         time.Duration
	Deadline      time.Time
}

// ladderLauncher is a qLauncher that can also run the stop ladder. fn answers
// it; gate, when set, holds every call until it is closed.
type ladderLauncher struct {
	*qLauncher
	mu    sync.Mutex
	calls []ladderCall
	fn    func(ctx context.Context, n int) (model.StopReply, error)
	gate  chan struct{}
	seen  chan struct{} // signalled when a call has started
}

func (l *ladderLauncher) StopLadder(ctx context.Context, h model.Host, kind, id string, grace time.Duration) (model.StopReply, error) {
	dl, _ := ctx.Deadline()
	l.mu.Lock()
	l.calls = append(l.calls, ladderCall{h.Hid, kind, id, grace, dl})
	n, g, seen, fn := len(l.calls), l.gate, l.seen, l.fn
	l.mu.Unlock()
	if seen != nil {
		select {
		case seen <- struct{}{}:
		default:
		}
	}
	if g != nil {
		<-g
	}
	return fn(ctx, n)
}

func (l *ladderLauncher) nCalls() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.calls) }

func confirmedReply() model.StopReply {
	return model.StopReply{Mode: model.StopModeLadder, Result: agent.StopResult{
		Schema: agent.SchemaStopV2, Verdict: agent.StopConfirmed, Reason: "populated 0 after 3s (within grace)",
		Steps: []agent.StopStep{
			{Step: "SIGNALED", At: t0, Detail: "SIGTERM"},
			{Step: "GRACE", At: t0, Detail: "polling"},
			{Step: "CONFIRMED", At: t0, Detail: "populated 0 after 3s (within grace)"},
		},
	}}
}

func unknownReply(why string) model.StopReply {
	return model.StopReply{Mode: model.StopModeLadder, Result: agent.StopResult{
		Schema: agent.SchemaStopV2, Verdict: agent.StopUnknown, Reason: why,
		Steps: []agent.StopStep{{Step: "SIGNALED", At: t0}, {Step: "GRACE", At: t0}, {Step: "KILLED", At: t0}, {Step: "UNKNOWN", At: t0, Detail: why}},
	}}
}

func alwaysConfirmed(context.Context, int) (model.StopReply, error) { return confirmedReply(), nil }

// stopRig is a queue rig whose launcher also runs ladders, with one host and a
// RUNNING placement.
func stopRig(t *testing.T, fn func(ctx context.Context, n int) (model.StopReply, error)) (*qrig, *ladderLauncher) {
	t.Helper()
	r := newQRig(t)
	r.host("node-1", 2)
	ll := &ladderLauncher{qLauncher: r.l, fn: fn}
	r.srv.Launcher = ll
	t.Cleanup(r.srv.WaitStops)
	return r, ll
}

func (r *qrig) runPlacement(mut func(m map[string]any)) string {
	r.t.Helper()
	code, b := r.post(mut)
	if code != 201 {
		r.t.Fatalf("run: %d %v", code, b)
	}
	return idOf(b)
}

func (r *qrig) stop(remote, id string, body any) (int, map[string]any) {
	r.t.Helper()
	return r.do("POST", "/v1/placements/"+id+"/stop", remote, body)
}

// waitStop waits for the stop block of id to leave the in-flight states.
func (r *qrig) waitStop(id string) model.StopBlock {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if p := r.get(id); p.Stop != nil && (p.Stop.State == model.StopConfirmed || p.Stop.State == model.StopUnknown) {
			return *p.Stop
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatalf("stop of %s did not end", id)
	return model.StopBlock{}
}

func stepsOf(sb model.StopBlock) []string {
	var out []string
	for _, s := range sb.Steps {
		out = append(out, s.Step)
	}
	return out
}

func (r *qrig) seatsFree(hid string) int {
	r.t.Helper()
	sn, err := r.st.Snapshot(context.Background(), hid)
	if err != nil {
		r.t.Fatal(err)
	}
	return sn.SeatsFree
}

func (r *qrig) lockHolder(repo string) string {
	r.t.Helper()
	h, err := r.st.RepoLockHolder(context.Background(), repo, r.now())
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

// 202 at once with a stop block, the ladder runs off the request (the launcher
// is held shut), a second POST is 409, and when the host proves the stop the
// placement ends CANCELLED/stopped with its seat and lock released.
func TestStopAcceptedThenConfirmedSettles(t *testing.T) {
	r, ll := stopRig(t, alwaysConfirmed)
	id := r.runPlacement(func(m map[string]any) { m["kind"] = "job"; m["lock_repo"] = "repo-a" })
	if r.lockHolder("repo-a") != id || r.seatsFree("node-1") != 1 {
		t.Fatal("precondition: seat and lock held")
	}
	ll.gate = make(chan struct{})
	ll.seen = make(chan struct{}, 1)

	code, b := r.stop(addrNode1, id, map[string]any{"grace_s": 30, "reason": "ci wedged"})
	if code != 202 {
		t.Fatalf("stop: %d %v", code, b)
	}
	st, _ := b["stop"].(map[string]any)
	if st["state"] != "REQUESTED" || st["grace_s"] != 30.0 || st["reason"] != "ci wedged" || st["requested_by"] != "studio-host" || b["state"] != "RUNNING" {
		t.Fatalf("reply %v", b)
	}
	<-ll.seen
	// in flight: counted, a second stop is refused, nothing is settled yet
	if c, f := r.do("GET", "/v1/fleet", addrMobile, nil); c != 200 || f["counts"].(map[string]any)["placements_stopping"] != 1.0 {
		t.Fatalf("fleet while stopping: %d %v", c, f["counts"])
	}
	if c, e := r.stop(addrNode1, id, nil); c != 409 || !strings.Contains(e["error"].(string), "already has a stop in flight") {
		t.Fatalf("second stop: %d %v", c, e)
	}
	if p := r.get(id); p.State != model.PlRunning || r.seatsFree("node-1") != 1 {
		t.Fatalf("settled before the host answered: %s", p.State)
	}
	close(ll.gate)
	sb := r.waitStop(id)
	if sb.State != model.StopConfirmed || sb.Mode != model.StopModeLadder || sb.EndedAt == nil {
		t.Fatalf("block %+v", sb)
	}
	if got := stepsOf(sb); strings.Join(got, ",") != "REQUESTED,SIGNALED,GRACE,CONFIRMED" {
		t.Fatalf("steps %v", got)
	}
	p := r.get(id)
	if p.State != model.PlCancelled || p.EndedAt == nil {
		t.Fatalf("placement %+v", p)
	}
	if r.seatsFree("node-1") != 2 || r.lockHolder("repo-a") != "" {
		t.Fatal("seat or lock still held after a confirmed stop")
	}
	var reason string
	if err := r.st.DB().QueryRow(`SELECT release_reason FROM fleet_lease_history WHERE placement_id=?`, id).Scan(&reason); err != nil || reason != "stopped" {
		t.Fatalf("lease release reason %q %v", reason, err)
	}
	if c, f := r.do("GET", "/v1/fleet", addrMobile, nil); c != 200 || f["counts"].(map[string]any)["placements_stopping"] != 0.0 {
		t.Fatalf("fleet after stop: %v", f["counts"])
	}
	// the ladder ran against the placement's host and kind with the asked grace
	c := ll.calls[0]
	if c.Hid != "node-1" || c.Kind != "job" || c.ID != id || c.Grace != 30*time.Second {
		t.Fatalf("ladder call %+v", c)
	}
	// the end path wrote the ledger row once
	rows, err := r.st.Ledger(context.Background(), 10)
	if err != nil || len(rows) != 1 || rows[0].PlacementID != id {
		t.Fatalf("ledger %v %v", rows, err)
	}
	// Evidence saw the settled placement
	r.mu.Lock()
	last := r.events[len(r.events)-1]
	r.mu.Unlock()
	if last.PlacementID != id || last.State != model.PlCancelled {
		t.Fatalf("evidence %+v", last)
	}
}
