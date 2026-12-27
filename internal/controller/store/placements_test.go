package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestCreatePlacement(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	p := newPlacement("p0", model.PlQueued, t0)
	p.Request.Classes = map[string]string{"cpu": "perf", "st": "st.local,st.shared"}
	p.Request.DurationEst = 5 * time.Hour
	p.Request.BudgetUSD = 12.5
	p.Decision = model.Decision{At: t0, Chosen: "node-1", Reason: "least loaded", Candidates: []model.Candidate{
		{Hid: "node-1", Eligible: true, SeatsFree: 2, Load1: 0.5, NProc: 16, AlwaysOn: true},
		{Hid: "mac1", Reasons: []string{"host not active"}},
	}}
	if err := s.CreatePlacement(ctx, p); err != nil {
		t.Fatal(err)
	}
	got, err := s.Placement(ctx, "p0")
	if err != nil {
		t.Fatal(err)
	}
	if got.PlacementID != "p0" || got.Kind != agent.KindJob || got.State != model.PlQueued || !got.CreatedAt.Equal(t0) {
		t.Fatalf("placement = %+v", got)
	}
	if got.Hid != "" || got.SlotIndex != nil || got.Unit != "" || got.StartedAt != nil || got.EndedAt != nil || got.ExitCode != nil || got.Launch != nil {
		t.Fatalf("unset fields populated: %+v", got)
	}
	if got.Request.Classes["st"] != "st.local,st.shared" || got.Request.DurationEst != 5*time.Hour || got.Request.BudgetUSD != 12.5 ||
		got.Request.Env["REF_A"] != "plain-a" || len(got.Request.Cmd) != 2 {
		t.Fatalf("request = %+v", got.Request)
	}
	if got.Decision.Chosen != "node-1" || len(got.Decision.Candidates) != 2 || got.Decision.Candidates[1].Reasons[0] != "host not active" {
		t.Fatalf("decision = %+v", got.Decision)
	}

	// Duplicate id.
	if err := s.CreatePlacement(ctx, p); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("duplicate err = %v", err)
	}
	// Only QUEUED and RESERVED.
	for _, st := range []string{model.PlLaunching, model.PlRunning, model.PlStartUnknown, model.PlExited, model.PlFailed, model.PlPreempted, model.PlCancelled, ""} {
		bad := newPlacement("bad-"+st, st, t0)
		if err := s.CreatePlacement(ctx, bad); !errors.Is(err, model.ErrBadState) {
			t.Fatalf("state %q err = %v", st, err)
		}
	}
	if _, err := s.Placement(ctx, "bad-RUNNING"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("bad placement was stored: %v", err)
	}
	// Reserved with a host and slot given.
	r := newPlacement("p1", model.PlReserved, t0.Add(time.Second))
	r.Hid, r.Unit = "node-1", "job-p1.scope"
	slot := 2
	r.SlotIndex = &slot
	if err := s.CreatePlacement(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Placement(ctx, "p1")
	if got.State != model.PlReserved || got.Hid != "node-1" || got.SlotIndex == nil || *got.SlotIndex != 2 || got.Unit != "job-p1.scope" {
		t.Fatalf("reserved placement = %+v", got)
	}
	// Kind falls back to the request's; an invalid kind is refused.
	k := newPlacement("p2", model.PlQueued, t0)
	k.Kind = ""
	k.Request.Kind = agent.KindAgent
	if err := s.CreatePlacement(ctx, k); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.Placement(ctx, "p2"); got.Kind != agent.KindAgent {
		t.Fatalf("kind = %q", got.Kind)
	}
	k = newPlacement("p3", model.PlQueued, t0)
	k.Kind, k.Request.Kind = "service", "service"
	if err := s.CreatePlacement(ctx, k); err == nil {
		t.Fatal("invalid kind accepted")
	}
	if _, err := s.Placement(ctx, "nope"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Placement err = %v", err)
	}
}

func TestPlacementsFilterOrderLimit(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if got, err := s.Placements(ctx, nil, 0); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty Placements = %#v, %v", got, err)
	}
	mustCreate(t, s, "a", model.PlQueued, t0)
	mustCreate(t, s, "b", model.PlReserved, t0.Add(1*time.Second))
	mustCreate(t, s, "c", model.PlQueued, t0.Add(2*time.Second))
	mustCreate(t, s, "d", model.PlQueued, t0.Add(3*time.Second))
	mustCreate(t, s, "e", model.PlQueued, t0.Add(3*time.Second)) // same created_at as d
	forceState(t, s, "d", model.PlRunning)

	ids := func(ps []model.Placement) string {
		out := ""
		for _, p := range ps {
			out += p.PlacementID
		}
		return out
	}
	all, err := s.Placements(ctx, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if ids(all) != "edcba" {
		t.Fatalf("all = %s", ids(all))
	}
	q, _ := s.Placements(ctx, []string{model.PlQueued}, 10)
	if ids(q) != "eca" {
		t.Fatalf("queued = %s", ids(q))
	}
	qr, _ := s.Placements(ctx, []string{model.PlQueued, model.PlReserved}, 10)
	if ids(qr) != "ecba" {
		t.Fatalf("queued+reserved = %s", ids(qr))
	}
	two, _ := s.Placements(ctx, nil, 2)
	if ids(two) != "ed" {
		t.Fatalf("limit 2 = %s", ids(two))
	}
	neg, _ := s.Placements(ctx, nil, -5)
	if len(neg) != 5 {
		t.Fatalf("negative limit returned %d", len(neg))
	}
	none, _ := s.Placements(ctx, []string{model.PlCancelled}, 10)
	if len(none) != 0 {
		t.Fatalf("cancelled = %s", ids(none))
	}
}

func TestSetPlacementStateTable(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	states := []string{
		model.PlQueued, model.PlReserved, model.PlLaunching, model.PlRunning, model.PlStartUnknown,
		model.PlExited, model.PlFailed, model.PlPreempted, model.PlCancelled,
	}
	allowed := map[string]bool{
		model.PlQueued + ">" + model.PlReserved:        true,
		model.PlReserved + ">" + model.PlLaunching:     true,
		model.PlLaunching + ">" + model.PlLaunching:    true,
		model.PlLaunching + ">" + model.PlRunning:      true,
		model.PlLaunching + ">" + model.PlStartUnknown: true,
		model.PlLaunching + ">" + model.PlFailed:       true,
		model.PlStartUnknown + ">" + model.PlRunning:   true,
	}
	n := 0
	for _, from := range states {
		for _, to := range states {
			n++
			id := fmt.Sprintf("t%d", n)
			mustCreate(t, s, id, model.PlQueued, t0)
			if from == model.PlReserved && to == model.PlLaunching {
				if _, err := s.Acquire(ctx, "node-1", id, "h", "job-"+id+".scope", t0); err != nil {
					t.Fatal(err)
				}
			}
			forceState(t, s, id, from)
			err := s.SetPlacementState(ctx, id, to, t0.Add(time.Minute), nil)
			cur, _ := s.Placement(ctx, id)
			if allowed[from+">"+to] {
				if err != nil || cur.State != to {
					t.Errorf("%s -> %s: err=%v state=%s", from, to, err, cur.State)
				}
			} else {
				if !errors.Is(err, model.ErrBadState) || cur.State != from {
					t.Errorf("%s -> %s: err=%v state=%s, want ErrBadState and unchanged", from, to, err, cur.State)
				}
			}
		}
	}
	if err := s.SetPlacementState(ctx, "ghost", model.PlRunning, t0, nil); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("ghost err = %v", err)
	}
}

func TestSetPlacementStateLaunchAndTimes(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustCreate(t, s, "p0", model.PlQueued, t0)
	// This fixture starts after admission; the lease requirement itself has
	// dedicated controls in TestReservedLaunchRequiresCurrentMatchingLease.
	forceState(t, s, "p0", model.PlLaunching)
	p, _ := s.Placement(ctx, "p0")
	if p.Launch != nil || p.Unit != "" || p.StartedAt != nil {
		t.Fatalf("after LAUNCHING = %+v", p)
	}

	// LAUNCHING -> LAUNCHING attaches the launch reply and fills the unit.
	lr := &agent.LaunchResult{
		Schema: agent.SchemaLaunch, Unit: "job-p0.scope", Slice: "agent-job_p0.slice", State: "failed",
		Reason: "set-property: agent: command execution disabled",
		Argv:   []string{"systemd-run", "--user", "--scope"}, SliceArgv: []string{"systemctl", "--user", "set-property"},
	}
	if err := s.SetPlacementState(ctx, "p0", model.PlLaunching, t0.Add(time.Second), lr); err != nil {
		t.Fatal(err)
	}
	p, _ = s.Placement(ctx, "p0")
	if p.State != model.PlLaunching || p.Launch == nil || p.Launch.Reason != lr.Reason || p.Launch.State != "failed" ||
		len(p.Launch.Argv) != 3 || len(p.Launch.SliceArgv) != 3 || p.Unit != "job-p0.scope" {
		t.Fatalf("after attach = %+v launch=%+v", p, p.Launch)
	}
	if p.StartedAt != nil || p.EndedAt != nil {
		t.Fatalf("times set by attach: %+v", p)
	}

	// RUNNING stamps started_at; a later launch result does not replace the unit.
	other := &agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: "job-other.scope", State: "started"}
	run := t0.Add(2 * time.Second)
	if err := s.SetPlacementState(ctx, "p0", model.PlRunning, run, other); err != nil {
		t.Fatal(err)
	}
	p, _ = s.Placement(ctx, "p0")
	if p.State != model.PlRunning || p.StartedAt == nil || !p.StartedAt.Equal(run) || p.Unit != "job-p0.scope" || p.Launch.State != "started" {
		t.Fatalf("after RUNNING = %+v", p)
	}

	// START_UNKNOWN -> RUNNING keeps an existing started_at.
	mustCreate(t, s, "p1", model.PlQueued, t0)
	forceState(t, s, "p1", model.PlStartUnknown)
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET started_at=? WHERE placement_id='p1'`, ts(t0)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlacementState(ctx, "p1", model.PlRunning, run, nil); err != nil {
		t.Fatal(err)
	}
	p, _ = s.Placement(ctx, "p1")
	if p.StartedAt == nil || !p.StartedAt.Equal(t0) {
		t.Fatalf("started_at overwritten: %+v", p.StartedAt)
	}

	// FAILED stamps ended_at and leaves the lease alone.
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "p2", t0)
	for _, st := range []string{model.PlLaunching, model.PlFailed} {
		if err := s.SetPlacementState(ctx, "p2", st, run, nil); err != nil {
			t.Fatal(err)
		}
	}
	p, _ = s.Placement(ctx, "p2")
	if p.State != model.PlFailed || p.EndedAt == nil || !p.EndedAt.Equal(run) {
		t.Fatalf("failed placement = %+v", p)
	}
	sn, _ := s.Snapshot(ctx, "node-1")
	if len(sn.Leases) != 1 {
		t.Fatalf("SetPlacementState touched the lease: %+v", sn.Leases)
	}
}

func TestReleaseReasonMapping(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		reason string
		want   string
	}{
		{"exited", model.PlExited},
		{"failed", model.PlFailed},
		{"preempted", model.PlPreempted},
		{"cancelled", model.PlCancelled},
		{"stopped", model.PlCancelled},
		{"unit_absent", model.PlExited},
		{"something-else", model.PlFailed},
	}
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	for i, c := range cases {
		id := fmt.Sprintf("r%d", i)
		now := t0.Add(time.Duration(i+1) * time.Minute)
		mustAcquire(t, s, "node-1", id, now)
		if err := s.SetPlacementState(ctx, id, model.PlLaunching, now, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPlacementState(ctx, id, model.PlRunning, now, nil); err != nil {
			t.Fatal(err)
		}
		code := 40 + i
		end := now.Add(10 * time.Second)
		if err := s.Release(ctx, id, c.reason, &code, end); err != nil {
			t.Fatalf("%s: %v", c.reason, err)
		}
		p, _ := s.Placement(ctx, id)
		if p.State != c.want || p.EndedAt == nil || !p.EndedAt.Equal(end) || p.ExitCode == nil || *p.ExitCode != code {
			t.Fatalf("%s: placement = %+v", c.reason, p)
		}
		sn, _ := s.Snapshot(ctx, "node-1")
		if len(sn.Leases) != 0 || sn.SeatsFree != 1 {
			t.Fatalf("%s: lease still held: %+v", c.reason, sn.Leases)
		}
		var reason string
		if err := s.DB().QueryRow(`SELECT release_reason FROM fleet_lease_history WHERE placement_id=?`, id).Scan(&reason); err != nil {
			t.Fatal(err)
		}
		if reason != c.reason {
			t.Fatalf("%s: history reason = %q", c.reason, reason)
		}
		// A second Release is a state error and changes nothing.
		other := 99
		if err := s.Release(ctx, id, "cancelled", &other, end.Add(time.Second)); !errors.Is(err, model.ErrBadState) {
			t.Fatalf("%s: second release err = %v", c.reason, err)
		}
		p2, _ := s.Placement(ctx, id)
		if p2.State != c.want || *p2.ExitCode != code || !p2.EndedAt.Equal(end) {
			t.Fatalf("%s: second release changed the placement: %+v", c.reason, p2)
		}
	}
}

func TestReleaseEdges(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)

	if err := s.Release(ctx, "ghost", "exited", nil, t0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown id err = %v", err)
	}

	// A queued placement with no lease can be cancelled; exit code stays nil.
	mustCreate(t, s, "q", model.PlQueued, t0)
	if err := s.Release(ctx, "q", "cancelled", nil, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	q, _ := s.Placement(ctx, "q")
	if q.State != model.PlCancelled || q.ExitCode != nil || q.EndedAt == nil {
		t.Fatalf("cancelled queued = %+v", q)
	}

	// An already-terminal placement that still holds a lease: the lease is
	// released even though the call reports ErrBadState.
	mustAcquire(t, s, "node-1", "held", t0)
	forceState(t, s, "held", model.PlExited)
	err := s.Release(ctx, "held", "exited", nil, t0.Add(time.Second))
	if !errors.Is(err, model.ErrBadState) {
		t.Fatalf("terminal-with-lease err = %v", err)
	}
	sn, _ := s.Snapshot(ctx, "node-1")
	if len(sn.Leases) != 0 || sn.SeatsFree != 1 {
		t.Fatalf("lease stayed held after state error: %+v", sn.Leases)
	}

	// A lease whose placement row is gone is still released before ErrNotFound.
	mustAcquire(t, s, "node-1", "orphan", t0)
	if _, err := s.DB().Exec(`DELETE FROM fleet_placements WHERE placement_id='orphan'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx, "orphan", "failed", nil, t0.Add(2*time.Second)); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("orphan err = %v", err)
	}
	sn, _ = s.Snapshot(ctx, "node-1")
	if len(sn.Leases) != 0 {
		t.Fatalf("orphan lease stayed held: %+v", sn.Leases)
	}

	// Empty reason is recorded as "released" and maps to FAILED.
	mustAcquire(t, s, "node-1", "blank", t0)
	if err := s.Release(ctx, "blank", "", nil, t0.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	b, _ := s.Placement(ctx, "blank")
	if b.State != model.PlFailed {
		t.Fatalf("blank reason state = %s", b.State)
	}
	var reason string
	if err := s.DB().QueryRow(`SELECT release_reason FROM fleet_lease_history WHERE placement_id='blank'`).Scan(&reason); err != nil || reason != "released" {
		t.Fatalf("blank reason = %q, %v", reason, err)
	}
}
