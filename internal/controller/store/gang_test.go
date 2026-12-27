package store

import (
	"context"
	"errors"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func gangSeat(hid, id string) model.GangSeat {
	return model.GangSeat{Hid: hid, PlacementID: id, Holder: "node-1/sess-a", Unit: "job-" + id + ".scope"}
}

func leaseCount(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM fleet_host_leases`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAcquireGangAllSeated: every member gets a seat in member order, each
// placement moves to RESERVED, and two members on one host take two slots.
func TestAcquireGangAllSeated(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	activeHost(t, s, "node-1", 2)
	activeHost(t, s, "node-2", 1)
	for _, id := range []string{"g0", "g1", "g2"} {
		mustCreate(t, s, id, model.PlQueued, t0)
	}
	ls, err := s.AcquireGang(ctx, []model.GangSeat{gangSeat("node-1", "g0"), gangSeat("node-2", "g1"), gangSeat("node-1", "g2")}, t0)
	if err != nil {
		t.Fatalf("AcquireGang: %v", err)
	}
	if len(ls) != 3 || ls[0].PlacementID != "g0" || ls[1].Hid != "node-2" || ls[2].PlacementID != "g2" {
		t.Fatalf("leases out of member order: %+v", ls)
	}
	if ls[0].SlotIndex == ls[2].SlotIndex {
		t.Fatalf("two members on node-1 share slot %d", ls[0].SlotIndex)
	}
	for _, id := range []string{"g0", "g1", "g2"} {
		p, err := s.Placement(ctx, id)
		if err != nil || p.State != model.PlReserved {
			t.Fatalf("placement %s: state %q err %v, want RESERVED", id, p.State, err)
		}
	}
}

// TestAcquireGangAllOrNothing: when the last member cannot be seated, the
// transaction rolls back: no lease is left for the members before it and
// every placement stays QUEUED.
func TestAcquireGangAllOrNothing(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	activeHost(t, s, "node-1", 1)
	activeHost(t, s, "node-2", 1)
	for _, id := range []string{"g0", "g1", "g2"} {
		mustCreate(t, s, id, model.PlQueued, t0)
	}
	// node-1 has one seat; members 0 and 2 both ask for it.
	_, err := s.AcquireGang(ctx, []model.GangSeat{gangSeat("node-1", "g0"), gangSeat("node-2", "g1"), gangSeat("node-1", "g2")}, t0)
	if !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("err = %v, want ErrNoSeat", err)
	}
	if n := leaseCount(t, s); n != 0 {
		t.Fatalf("%d leases left after a refused gang, want 0", n)
	}
	for _, id := range []string{"g0", "g1", "g2"} {
		p, err := s.Placement(ctx, id)
		if err != nil || p.State != model.PlQueued || p.Hid != "" {
			t.Fatalf("placement %s: state %q hid %q err %v, want QUEUED with no host", id, p.State, p.Hid, err)
		}
	}
	// The seats are all still free: a single Acquire on each host succeeds.
	mustAcquire(t, s, "node-1", "solo1", t0)
	mustAcquire(t, s, "node-2", "solo2", t0)
}

// TestAcquireGangRefusesBadMember: a member whose placement is not QUEUED
// fails the whole gang (no partial reservation), and an empty gang is refused.
func TestAcquireGangRefusesBadMember(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	activeHost(t, s, "node-1", 4)
	mustCreate(t, s, "g0", model.PlQueued, t0)
	mustCreate(t, s, "g1", model.PlQueued, t0)
	forceState(t, s, "g1", model.PlCancelled)
	_, err := s.AcquireGang(ctx, []model.GangSeat{gangSeat("node-1", "g0"), gangSeat("node-1", "g1")}, t0)
	if !errors.Is(err, model.ErrBadState) {
		t.Fatalf("err = %v, want ErrBadState", err)
	}
	if n := leaseCount(t, s); n != 0 {
		t.Fatalf("%d leases left, want 0", n)
	}
	if _, err := s.AcquireGang(ctx, nil, t0); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("empty gang: err = %v, want ErrConflict", err)
	}
}
