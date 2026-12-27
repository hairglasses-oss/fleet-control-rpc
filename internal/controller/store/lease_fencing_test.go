package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestExpiredLaunchFencesCapacity(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{model.PlLaunching, model.PlRunning, model.PlStartUnknown} {
		t.Run(state, func(t *testing.T) {
			s := newStore(t)
			activeHost(t, s, "node-1", 1)
			mustAcquire(t, s, "node-1", "old", t0)
			forceState(t, s, "old", state)
			now := t0.Add(model.LeaseTTL + time.Second)
			if ex, err := s.Expire(ctx, now); err != nil || len(ex) != 1 {
				t.Fatalf("expire: %+v %v", ex, err)
			}
			sn, err := s.Snapshot(ctx, "node-1")
			if err != nil || sn.SeatsFree != 0 {
				t.Fatalf("unsettled %s advertised capacity: %+v %v", state, sn, err)
			}
			mustCreate(t, s, "new", model.PlQueued, now)
			if _, err := s.Acquire(ctx, "node-1", "new", "h", "job-new.scope", now); !errors.Is(err, model.ErrNoSeat) {
				t.Fatalf("unsettled %s must fence seat: %v", state, err)
			}
			old, _ := s.Placement(ctx, "old")
			if old.State != state {
				t.Fatalf("expiry changed operation to %s", old.State)
			}
			// A confirmed exit settles the placement even though its lease
			// already moved to history; the next acquire advances its epoch.
			if err := s.Release(ctx, "old", "exited", nil, now); err != nil {
				t.Fatal(err)
			}
			sn, err = s.Snapshot(ctx, "node-1")
			if err != nil || sn.SeatsFree != 1 {
				t.Fatalf("settled capacity not advertised: %+v %v", sn, err)
			}
			l, err := s.Acquire(ctx, "node-1", "new", "h", "job-new.scope", now)
			if err != nil || l.SlotIndex != 0 || l.Epoch != 2 {
				t.Fatalf("settled capacity: %+v %v", l, err)
			}
		})
	}
}

func TestExpiredFenceDoesNotConsumeOtherSeatsOrHosts(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	activeHost(t, s, "node-2", 1)
	mustAcquire(t, s, "node-1", "old", t0)
	forceState(t, s, "old", model.PlRunning)
	now := t0.Add(model.LeaseTTL + time.Second)
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"node-1", "node-2"} {
		sn, err := s.Snapshot(ctx, host)
		if err != nil || sn.SeatsFree != 1 {
			t.Fatalf("%s unaffected capacity: %+v %v", host, sn, err)
		}
	}
	if l := mustAcquire(t, s, "node-1", "new", now); l.SlotIndex != 1 {
		t.Fatalf("expected unfenced seat 1, got %+v", l)
	}
	if l := mustAcquire(t, s, "node-2", "other", now); l.SlotIndex != 0 {
		t.Fatalf("other host seat fenced: %+v", l)
	}
}

func TestExpiredUnlaunchedAndTerminalPlacementsDoNotFence(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{model.PlQueued, model.PlReserved, model.PlExited, model.PlFailed, model.PlCancelled, model.PlPreempted} {
		t.Run(state, func(t *testing.T) {
			s := newStore(t)
			activeHost(t, s, "node-1", 1)
			mustAcquire(t, s, "node-1", "old", t0)
			forceState(t, s, "old", state)
			now := t0.Add(model.LeaseTTL + time.Second)
			if _, err := s.Expire(ctx, now); err != nil {
				t.Fatal(err)
			}
			if l := mustAcquire(t, s, "node-1", "new", now); l.SlotIndex != 0 {
				t.Fatalf("seat unavailable: %+v", l)
			}
		})
	}
}

func TestExpiredFenceSurvivesNullPlacementSlotUsingHistory(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "old", t0)
	forceState(t, s, "old", model.PlRunning)
	now := t0.Add(model.LeaseTTL + time.Second)
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET slot_index=NULL WHERE placement_id='old'`); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, "new", model.PlQueued, now)
	if _, err := s.Acquire(ctx, "node-1", "new", "h", "job-new.scope", now); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("history must still fence its seat: %v", err)
	}
}

func TestUnassignedNullSlotFencesHostWithoutGuessingSeatZero(t *testing.T) {
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	mustCreate(t, s, "unassigned", model.PlQueued, t0)
	forceState(t, s, "unassigned", model.PlRunning)
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET hid='node-1' WHERE placement_id='unassigned'`); err != nil {
		t.Fatal(err)
	}
	// NULL is not slot zero: no recoverable association means the whole
	// host is uncertain, so neither of its seats can be advertised/admitted.
	sn, err := s.Snapshot(context.Background(), "node-1")
	if err != nil || sn.SeatsFree != 0 {
		t.Fatalf("unknown association must fence host: %+v %v", sn, err)
	}
	mustCreate(t, s, "new", model.PlQueued, t0)
	if _, err := s.Acquire(context.Background(), "node-1", "new", "h", "job-new.scope", t0); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("unknown association admitted work: %v", err)
	}
}

func TestNullSlotRecoversCurrentLeaseWithoutBlockingOtherSeat(t *testing.T) {
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	mustAcquire(t, s, "node-1", "old", t0)
	forceState(t, s, "old", model.PlRunning)
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET slot_index=NULL WHERE placement_id='old'`); err != nil {
		t.Fatal(err)
	}
	sn, err := s.Snapshot(context.Background(), "node-1")
	if err != nil || sn.SeatsFree != 1 {
		t.Fatalf("current lease association lost: %+v %v", sn, err)
	}
	if l := mustAcquire(t, s, "node-1", "new", t0); l.SlotIndex != 1 {
		t.Fatalf("expected unassociated seat 1 free: %+v", l)
	}
}

func TestCurrentOrLatestAssociationWinsOverOldReservation(t *testing.T) {
	ctx := context.Background()
	for _, nullSlot := range []bool{false, true} {
		t.Run(map[bool]string{false: "current", true: "latest-history"}[nullSlot], func(t *testing.T) {
			s := newStore(t)
			activeHost(t, s, "node-1", 2)
			mustAcquire(t, s, "node-1", "old", t0)
			now := t0.Add(model.LeaseTTL + time.Second)
			if _, err := s.Expire(ctx, now); err != nil {
				t.Fatal(err)
			}
			mustAcquire(t, s, "node-1", "occupant", now)
			if l, err := s.Acquire(ctx, "node-1", "old", "h", "job-old.scope", now); err != nil || l.SlotIndex != 1 {
				t.Fatalf("reacquire: %+v %v", l, err)
			}
			forceState(t, s, "old", model.PlRunning)
			if nullSlot {
				now = now.Add(model.LeaseTTL + time.Second)
				if _, err := s.Expire(ctx, now); err != nil {
					t.Fatal(err)
				}
				if _, err := s.DB().Exec(`UPDATE fleet_placements SET slot_index=NULL WHERE placement_id='old'`); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Release(ctx, "occupant", "exited", nil, now); err != nil {
				t.Fatal(err)
			}
			sn, err := s.Snapshot(ctx, "node-1")
			if err != nil || sn.SeatsFree != 1 {
				t.Fatalf("old reservation fenced free seat: %+v %v", sn, err)
			}
			if l := mustAcquire(t, s, "node-1", "new", now); l.SlotIndex != 0 {
				t.Fatalf("old reservation fenced seat 0: %+v", l)
			}
		})
	}
}

func TestExpiredRunningFenceUntilAbsenceReconciled(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "old", t0)
	forceState(t, s, "old", model.PlRunning)
	now := t0.Add(model.LeaseTTL + time.Second)
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	// A successful heartbeat that still lists the unit does not settle it.
	if _, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{{Unit: "job-old.scope", Active: true}}}, now); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, "new", model.PlQueued, now)
	if _, err := s.Acquire(ctx, "node-1", "new", "h", "job-new.scope", now); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("listed process lost fence: %v", err)
	}
	r, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1"}, now)
	if err != nil || len(r.Absent) != 1 {
		t.Fatalf("absence: %+v %v", r, err)
	}
	// Observing absence alone does not release: the controller must settle
	// the identified operation explicitly before another acquire succeeds.
	if _, err := s.Acquire(ctx, "node-1", "new", "h", "job-new.scope", now); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("unsettled absence lost fence: %v", err)
	}
	if err := s.Release(ctx, r.Absent[0].PlacementID, "exited", nil, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(ctx, "node-1", "new", "h", "job-new.scope", now); err != nil {
		t.Fatalf("settled absence did not free capacity: %v", err)
	}
}

func TestExpiredFenceReleasedByJobExitReceipt(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "old-job", t0)
	forceState(t, s, "old-job", model.PlRunning)
	now := t0.Add(model.LeaseTTL + time.Second)
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, "new-job", model.PlQueued, now)
	if _, err := s.Acquire(ctx, "node-1", "new-job", "h", "job-new-job.scope", now); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("expected fenced seat before exit: %v", err)
	}
	r := accounting.ExitReceipt{Schema: accounting.ExitSchema, PlacementID: "old-job", Unit: "job-old-job.scope", StartedAt: t0, EndedAt: now, ExitCode: 0}
	if err := s.RecordJobExit(ctx, "node-1", r, nil, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(ctx, "node-1", "new-job", "h", "job-new-job.scope", now); err != nil {
		t.Fatalf("confirmed exit failed to release fenced seat: %v", err)
	}
}
