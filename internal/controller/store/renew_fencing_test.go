package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestRenewExpiredCannotStealAnotherOperationFence(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	mustAcquire(t, s, "node-1", "legacy", t0)
	now := t0.Add(model.LeaseTTL + time.Second)
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	// Model persisted state from the former controller: the original lease
	// expired while RESERVED and its slot was reused before it launched.
	mustAcquire(t, s, "node-1", "occupant", now)
	mustAcquire(t, s, "node-1", "other", now)
	forceState(t, s, "legacy", model.PlRunning)
	forceState(t, s, "other", model.PlRunning)
	now = now.Add(model.LeaseTTL + time.Second)
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	// Keep occupant live on slot zero; other has an expired RUNNING fence
	// on slot one. Reconciliation cannot give either slot to legacy.
	if _, err := s.DB().Exec(`INSERT INTO fleet_host_leases SELECT hid,slot_index,placement_id,epoch,holder,unit,acquired_at,heartbeat_at,ttl_s,NULL,NULL FROM fleet_lease_history WHERE placement_id='occupant'`); err != nil {
		t.Fatal(err)
	}
	r, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{{Unit: "job-legacy", PlacementID: "legacy", Active: true}}}, now)
	if err != nil || len(r.Outcomes) != 1 || r.Outcomes[0].Verdict != "orphan" {
		t.Fatalf("unsafe restore: %+v %v", r, err)
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM fleet_host_leases WHERE placement_id='legacy'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("restoration stole fenced capacity: %d %v", n, err)
	}
}

func TestRenewExpiredCyclesUseLatestHistory(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "old", t0)
	forceState(t, s, "old", model.PlRunning)
	now := t0
	for epoch := int64(2); epoch <= 3; epoch++ {
		now = now.Add(model.LeaseTTL + time.Second)
		if _, err := s.Expire(ctx, now); err != nil {
			t.Fatal(err)
		}
		r, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{{Unit: "job-old", PlacementID: "old", Active: true}}}, now)
		if err != nil || len(r.Outcomes) != 1 || r.Outcomes[0].Verdict != "renewed" || len(r.Absent) != 0 {
			t.Fatalf("restore: %+v %v", r, err)
		}
		snap, err := s.Snapshot(ctx, "node-1")
		if err != nil || len(snap.Leases) != 1 || snap.Leases[0].Epoch != epoch || snap.SeatsFree != 0 {
			t.Fatalf("restored snapshot: %+v %v", snap, err)
		}
	}
	now = now.Add(model.LeaseTTL + time.Second)
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	r, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1"}, now)
	if err != nil || len(r.Absent) != 1 || r.Absent[0].Epoch != 3 {
		t.Fatalf("expected one latest absence, not old history duplicates: %+v %v", r, err)
	}
}
