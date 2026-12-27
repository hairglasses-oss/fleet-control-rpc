package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestAcquireLowestSlotAndEpoch(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)

	l0 := mustAcquire(t, s, "node-1", "p0", t0)
	if l0.SlotIndex != 0 || l0.Epoch != 1 || l0.TTL != model.LeaseTTL || !l0.AcquiredAt.Equal(t0) || !l0.HeartbeatAt.Equal(t0) {
		t.Fatalf("p0 lease = %+v", l0)
	}
	l1 := mustAcquire(t, s, "node-1", "p1", t0)
	if l1.SlotIndex != 1 || l1.Epoch != 1 {
		t.Fatalf("p1 lease = %+v", l1)
	}

	// Placement moved to RESERVED with hid, slot and unit.
	p, err := s.Placement(ctx, "p0")
	if err != nil {
		t.Fatal(err)
	}
	if p.State != model.PlReserved || p.Hid != "node-1" || p.SlotIndex == nil || *p.SlotIndex != 0 || p.Unit != "job-p0.scope" {
		t.Fatalf("p0 placement = %+v", p)
	}

	// Free slot 0, re-acquire: lowest free slot again, epoch 2.
	if err := s.Release(ctx, "p0", "exited", nil, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	l2 := mustAcquire(t, s, "node-1", "p2", t0.Add(2*time.Second))
	if l2.SlotIndex != 0 || l2.Epoch != 2 {
		t.Fatalf("p2 lease = %+v", l2)
	}
	// And once more: slot 0 epoch 3, while slot 1 stays at epoch 1.
	if err := s.Release(ctx, "p2", "exited", nil, t0.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	l3 := mustAcquire(t, s, "node-1", "p3", t0.Add(4*time.Second))
	if l3.SlotIndex != 0 || l3.Epoch != 3 {
		t.Fatalf("p3 lease = %+v", l3)
	}
	sn, _ := s.Snapshot(ctx, "node-1")
	if len(sn.Leases) != 2 || sn.Leases[1].SlotIndex != 1 || sn.Leases[1].Epoch != 1 {
		t.Fatalf("leases = %+v", sn.Leases)
	}
}

func TestAcquireErrors(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	ensure(t, s, "node-2") // no seats

	if _, err := s.Acquire(ctx, "node-1", "ghost", "h", "u", t0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown placement err = %v", err)
	}
	mustCreate(t, s, "p0", model.PlQueued, t0)
	if _, err := s.Acquire(ctx, "node-2", "p0", "h", "job-p0.scope", t0); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("no seats err = %v", err)
	}
	if _, err := s.Acquire(ctx, "nohost", "p0", "h", "job-p0.scope", t0); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("no host err = %v", err)
	}
	// A failed Acquire changed nothing.
	p, _ := s.Placement(ctx, "p0")
	if p.State != model.PlQueued || p.Hid != "" {
		t.Fatalf("p0 after failed acquire = %+v", p)
	}
	if _, err := s.Acquire(ctx, "node-1", "p0", "h", "job-p0.scope", t0); err != nil {
		t.Fatal(err)
	}
	// Second Acquire for the same placement.
	if _, err := s.Acquire(ctx, "node-1", "p0", "h", "job-p0.scope", t0); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("double acquire err = %v", err)
	}
	// A placement that is not QUEUED/RESERVED cannot acquire.
	mustCreate(t, s, "p1", model.PlQueued, t0)
	forceState(t, s, "p1", model.PlRunning)
	if _, err := s.Acquire(ctx, "node-1", "p1", "h", "job-p1.scope", t0); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("running acquire err = %v", err)
	}
	// RESERVED without a lease may acquire.
	mustCreate(t, s, "p2", model.PlReserved, t0)
	if err := s.Release(ctx, "p0", "exited", nil, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(ctx, "node-1", "p2", "h", "job-p2.scope", t0); err != nil {
		t.Fatalf("reserved acquire: %v", err)
	}
}

func TestAcquireConcurrent(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)
	const n = 8
	for i := 0; i < n; i++ {
		mustCreate(t, s, fmt.Sprintf("c%d", i), model.PlQueued, t0)
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	leases := make([]model.Lease, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("c%d", i)
			leases[i], errs[i] = s.Acquire(ctx, "node-1", id, "h", "job-"+id+".scope", t0)
		}(i)
	}
	wg.Wait()
	ok, noSeat := 0, 0
	slots := map[int]bool{}
	for i := 0; i < n; i++ {
		switch {
		case errs[i] == nil:
			ok++
			if slots[leases[i].SlotIndex] {
				t.Fatalf("slot %d leased twice", leases[i].SlotIndex)
			}
			slots[leases[i].SlotIndex] = true
			if leases[i].Epoch != 1 {
				t.Fatalf("epoch = %d", leases[i].Epoch)
			}
		case errors.Is(errs[i], model.ErrNoSeat):
			noSeat++
		default:
			t.Fatalf("unexpected error: %v", errs[i])
		}
	}
	if ok != 3 || noSeat != 5 {
		t.Fatalf("ok=%d noSeat=%d", ok, noSeat)
	}
	sn, _ := s.Snapshot(ctx, "node-1")
	if len(sn.Leases) != 3 || sn.SeatsFree != 0 {
		t.Fatalf("snapshot leases=%d free=%d", len(sn.Leases), sn.SeatsFree)
	}
}

func TestRenew(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 4)
	mustAcquire(t, s, "node-1", "p1", t0)
	mustAcquire(t, s, "node-1", "p2", t0)
	mustAcquire(t, s, "node-1", "p3", t0)

	now := t0.Add(45 * time.Second)
	hb := agent.Heartbeat{
		Schema: agent.SchemaHeartbeat, Hid: "node-1", At: now, Load1: 2.25, NProc: 32,
		Units: []agent.UnitState{
			{Unit: "job-p1.scope", Kind: agent.KindJob, PlacementID: "p1", Active: true},
			{Unit: "job-p9.scope", Kind: agent.KindJob, PlacementID: "p9", Active: true},
			{Unit: "agent-other.scope", Kind: agent.KindAgent, Active: true, Foreign: true},
			{Unit: "job-p2.scope", Kind: agent.KindJob, PlacementID: "p2", Active: false},
		},
	}
	res, err := s.Renew(ctx, hb, now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Hid != "node-1" || !res.At.Equal(now) || len(res.Outcomes) != 4 {
		t.Fatalf("result = %+v", res)
	}
	want := []model.RenewOutcome{
		{Unit: "job-p1.scope", PlacementID: "p1", Verdict: "renewed"},
		{Unit: "job-p9.scope", PlacementID: "p9", Verdict: "orphan"},
		{Unit: "agent-other.scope", Verdict: "foreign"},
		{Unit: "job-p2.scope", PlacementID: "p2", Verdict: "ignored"},
	}
	for i, w := range want {
		g := res.Outcomes[i]
		if g.Unit != w.Unit || g.PlacementID != w.PlacementID || g.Verdict != w.Verdict || g.Reason == "" && w.Verdict != "renewed" {
			t.Fatalf("outcome %d = %+v, want %+v", i, g, w)
		}
	}
	// p3 was not listed: it is absent. p2 was listed (inactive), so it is not.
	if len(res.Absent) != 1 || res.Absent[0].PlacementID != "p3" {
		t.Fatalf("absent = %+v", res.Absent)
	}

	sn, _ := s.Snapshot(ctx, "node-1")
	if sn.Load1 != 2.25 || sn.NProc != 32 || sn.Host.LastHeartbeat == nil || !sn.Host.LastHeartbeat.Equal(now) {
		t.Fatalf("host heartbeat fields = load1 %v nproc %d hb %v", sn.Load1, sn.NProc, sn.Host.LastHeartbeat)
	}
	for _, l := range sn.Leases {
		switch l.PlacementID {
		case "p1":
			if !l.HeartbeatAt.Equal(now) {
				t.Fatalf("p1 heartbeat = %v", l.HeartbeatAt)
			}
		default:
			if !l.HeartbeatAt.Equal(t0) {
				t.Fatalf("%s heartbeat moved to %v", l.PlacementID, l.HeartbeatAt)
			}
		}
	}
}

func TestRenewNeverReleases(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "p1", t0)
	late := t0.Add(10 * time.Minute) // far past the TTL
	res, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{{Unit: "job-p1.scope", Active: true}}}, late)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].Verdict != "renewed" {
		t.Fatalf("outcomes = %+v", res.Outcomes)
	}
	exp, err := s.Expire(ctx, late)
	if err != nil || len(exp) != 0 {
		t.Fatalf("Expire after late renew = %v, %v", exp, err)
	}
	// Renew with an empty heartbeat reports the lease absent and keeps it.
	res, _ = s.Renew(ctx, agent.Heartbeat{Hid: "node-1"}, late.Add(time.Second))
	if len(res.Absent) != 1 {
		t.Fatalf("absent = %+v", res.Absent)
	}
	sn, _ := s.Snapshot(ctx, "node-1")
	if len(sn.Leases) != 1 {
		t.Fatalf("lease released by Renew: %+v", sn.Leases)
	}
}

func TestRenewOfflineHost(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	ensure(t, s, "node-2") // never verified
	for _, hid := range []string{"node-1", "node-2"} {
		if err := s.SetHostState(ctx, hid, model.HostOffline, "no heartbeat", t0); err != nil {
			t.Fatal(err)
		}
	}
	now := t0.Add(time.Minute)
	for _, hid := range []string{"node-1", "node-2"} {
		if _, err := s.Renew(ctx, agent.Heartbeat{Hid: hid}, now); err != nil {
			t.Fatal(err)
		}
	}
	h1, _ := s.Host(ctx, "node-1")
	if h1.State != model.HostActive || h1.StateReason != "heartbeat" || !h1.StateSince.Equal(now) {
		t.Fatalf("verified host after heartbeat = %+v", h1)
	}
	h2, _ := s.Host(ctx, "node-2")
	if h2.State != model.HostUnverified {
		t.Fatalf("unverified host after heartbeat = %+v", h2)
	}
	// A draining host keeps its state across heartbeats.
	if err := s.SetHostState(ctx, "node-1", model.HostDraining, "op", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1"}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	h1, _ = s.Host(ctx, "node-1")
	if h1.State != model.HostDraining {
		t.Fatalf("draining host = %+v", h1)
	}
}

func TestExpire(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)
	mustAcquire(t, s, "node-1", "p0", t0)
	mustAcquire(t, s, "node-1", "p1", t0.Add(60*time.Second))
	// p0 runs: Expire must leave it RUNNING.
	for _, st := range []string{model.PlLaunching, model.PlRunning} {
		if err := s.SetPlacementState(ctx, "p0", st, t0, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Exactly TTL after the heartbeat: not expired.
	exp, err := s.Expire(ctx, t0.Add(90*time.Second))
	if err != nil || len(exp) != 0 {
		t.Fatalf("Expire at 90s = %v, %v", exp, err)
	}
	now := t0.Add(91 * time.Second)
	exp, err = s.Expire(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(exp) != 1 || exp[0].PlacementID != "p0" || exp[0].ReleaseReason != "expired" || exp[0].ReleasedAt == nil || !exp[0].ReleasedAt.Equal(now) {
		t.Fatalf("expired = %+v", exp)
	}
	p0, _ := s.Placement(ctx, "p0")
	if p0.State != model.PlRunning || p0.EndedAt != nil {
		t.Fatalf("p0 after expire = %+v", p0)
	}
	sn, _ := s.Snapshot(ctx, "node-1")
	if len(sn.Leases) != 1 || sn.Leases[0].PlacementID != "p1" || sn.SeatsFree != 1 {
		t.Fatalf("snapshot after expire: leases=%+v free=%d", sn.Leases, sn.SeatsFree)
	}
	var n int
	var reason string
	if err := s.DB().QueryRow(`SELECT COUNT(*), MAX(release_reason) FROM fleet_lease_history WHERE placement_id='p0'`).Scan(&n, &reason); err != nil {
		t.Fatal(err)
	}
	if n != 1 || reason != "expired" {
		t.Fatalf("history rows=%d reason=%q", n, reason)
	}

	// The expired RUNNING placement still fences slot 0; the unrelated
	// free slot 2 is usable, while p1 expires later.
	l := mustAcquire(t, s, "node-1", "p2", now)
	if l.SlotIndex != 2 || l.Epoch != 1 {
		t.Fatalf("re-acquire = %+v", l)
	}
	exp, _ = s.Expire(ctx, t0.Add(151*time.Second))
	if len(exp) != 1 || exp[0].PlacementID != "p1" {
		t.Fatalf("second expire = %+v", exp)
	}
	// Release of the expired placement's (already gone) lease still ends it.
	if err := s.Release(ctx, "p0", "unit_absent", nil, now); err != nil {
		t.Fatal(err)
	}
	p0, _ = s.Placement(ctx, "p0")
	if p0.State != model.PlExited {
		t.Fatalf("p0 after release = %+v", p0)
	}
}
