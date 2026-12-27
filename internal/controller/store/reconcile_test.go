package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestRenewLegacyUnitAndExpiredAbsence(t *testing.T) {
	ctx := context.Background()
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "canonical", true: "legacy"}[legacy], func(t *testing.T) {
			s := newStore(t)
			activeHost(t, s, "node-1", 1)
			ensure(t, s, "node-2")
			mustCreate(t, s, "p1", model.PlQueued, t0)
			unit := "job-p1.scope"
			if legacy {
				unit = "job-p1"
			}
			if _, err := s.Acquire(ctx, "node-1", "p1", "holder", unit, t0); err != nil {
				t.Fatal(err)
			}
			forceState(t, s, "p1", model.PlRunning)
			hb := agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{{Unit: "job-p1.scope", PlacementID: "p1", Active: true}}}
			now := t0.Add(time.Second)
			r, err := s.Renew(ctx, hb, now)
			if err != nil || len(r.Absent) != 0 || len(r.Outcomes) != 1 || r.Outcomes[0].Verdict != "renewed" {
				t.Fatalf("renew: %+v %v", r, err)
			}
			hb.Units[0].PlacementID = "different"
			r, err = s.Renew(ctx, hb, now.Add(time.Second))
			if err != nil || len(r.Absent) != 0 || r.Outcomes[0].Verdict != "denied" {
				t.Fatalf("identity: %+v %v", r, err)
			}
			sn, _ := s.Snapshot(ctx, "node-1")
			if !sn.Leases[0].HeartbeatAt.Equal(now) {
				t.Fatal("mismatched placement renewed the lease")
			}
			now = now.Add(model.LeaseTTL + time.Second)
			if ex, err := s.Expire(ctx, now); err != nil || len(ex) != 1 {
				t.Fatalf("expire: %+v %v", ex, err)
			}
			hb.Units[0].PlacementID = "p1"
			for _, u := range []agent.UnitState{
				{Unit: "job-p1.scope", Active: true},
				{Unit: "job-p1.scope", Active: false},
				{Unit: "job-p1.scope", Foreign: true},
			} {
				hb.Units = []agent.UnitState{u}
				r, err = s.Renew(ctx, hb, now)
				if err != nil || len(r.Absent) != 0 {
					t.Fatalf("listed unit is not absent: %+v %v", r, err)
				}
			}
			r, err = s.Renew(ctx, agent.Heartbeat{Hid: "node-2"}, now)
			if err != nil || len(r.Absent) != 0 {
				t.Fatalf("other host: %+v %v", r, err)
			}
			for _, state := range []string{model.PlReserved, model.PlLaunching, model.PlStartUnknown, model.PlExited} {
				forceState(t, s, "p1", state)
				r, err = s.Renew(ctx, agent.Heartbeat{Hid: "node-1"}, now)
				if err != nil || len(r.Absent) != 0 {
					t.Fatalf("state %s: %+v %v", state, r, err)
				}
			}
			forceState(t, s, "p1", model.PlRunning)
			r, err = s.Renew(ctx, agent.Heartbeat{Hid: "node-1"}, now)
			if err != nil || len(r.Absent) != 1 || r.Absent[0].PlacementID != "p1" || r.Absent[0].ReleasedAt == nil {
				t.Fatalf("expired absence: %+v %v", r, err)
			}
		})
	}
}

// TestRenewFailedScopeReadsAbsent: a job scope stopped by RuntimeMaxSec stays
// loaded as failed with nothing in it (Observed, placement
// 01arz3ndektsv4rrffq69g5fa3 read RUNNING for 14 min after its scope failed and
// held the deploy quiescence gate). A failed, non-foreign unit is not "listed":
// its RUNNING operation reads absent both while the lease is unreleased and
// after it expired. A merely inactive unit (no failed sub-state) and a failed
// foreign unit are still listed, and a failed unit never settles a non-RUNNING
// operation.
func TestRenewFailedScopeReadsAbsent(t *testing.T) {
	ctx := context.Background()
	failed := agent.UnitState{Unit: "job-p1.scope", Kind: agent.KindJob, PlacementID: "p1", Active: false, SubState: "failed"}
	setup := func(t *testing.T) *Store {
		s := newStore(t)
		activeHost(t, s, "node-1", 1)
		mustCreate(t, s, "p1", model.PlQueued, t0)
		if _, err := s.Acquire(ctx, "node-1", "p1", "holder", "job-p1.scope", t0); err != nil {
			t.Fatal(err)
		}
		forceState(t, s, "p1", model.PlRunning)
		return s
	}
	t.Run("unreleased lease", func(t *testing.T) {
		s := setup(t)
		r, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{failed}}, t0.Add(time.Second))
		if err != nil || len(r.Absent) != 1 || r.Absent[0].PlacementID != "p1" {
			t.Fatalf("failed scope with a live lease must read absent: %+v %v", r, err)
		}
		if len(r.Outcomes) != 1 || r.Outcomes[0].Verdict != "ignored" || r.Outcomes[0].Reason != "failed (read as absent)" {
			t.Fatalf("outcome: %+v", r.Outcomes)
		}
	})
	t.Run("expired lease", func(t *testing.T) {
		s := setup(t)
		now := t0.Add(model.LeaseTTL + time.Second)
		if ex, err := s.Expire(ctx, now); err != nil || len(ex) != 1 {
			t.Fatalf("expire: %+v %v", ex, err)
		}
		r, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{failed}}, now)
		if err != nil || len(r.Absent) != 1 || r.Absent[0].PlacementID != "p1" {
			t.Fatalf("failed scope with an expired lease must read absent: %+v %v", r, err)
		}
	})
	t.Run("still listed", func(t *testing.T) {
		s := setup(t)
		now := t0.Add(model.LeaseTTL + time.Second)
		if _, err := s.Expire(ctx, now); err != nil {
			t.Fatal(err)
		}
		for _, u := range []agent.UnitState{
			{Unit: "job-p1.scope", PlacementID: "p1", Active: false, SubState: "dead"},
			{Unit: "job-p1.scope", PlacementID: "p1", Active: false, SubState: "failed", Foreign: true},
		} {
			r, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{u}}, now)
			if err != nil || len(r.Absent) != 0 {
				t.Fatalf("%+v must stay listed: %+v %v", u, r, err)
			}
		}
		for _, state := range []string{model.PlReserved, model.PlLaunching, model.PlStartUnknown, model.PlExited} {
			forceState(t, s, "p1", state)
			r, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{failed}}, now)
			if err != nil || len(r.Absent) != 0 {
				t.Fatalf("state %s: a failed unit reports absence for RUNNING only: %+v %v", state, r, err)
			}
		}
	})
}

func TestRenewReinsertsAliveUnitForExpiredLease(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	mustCreate(t, s, "p1", model.PlQueued, t0)
	if _, err := s.Acquire(ctx, "node-1", "p1", "holder", "job-p1.scope", t0); err != nil {
		t.Fatal(err)
	}
	forceState(t, s, "p1", model.PlRunning)
	now := t0.Add(model.LeaseTTL + time.Second)
	if ex, err := s.Expire(ctx, now); err != nil || len(ex) != 1 {
		t.Fatalf("expire: %+v %v", ex, err)
	}
	hb := agent.Heartbeat{
		Hid:   "node-1",
		Units: []agent.UnitState{{Unit: "job-p1.scope", PlacementID: "p1", Active: true}},
	}
	r, err := s.Renew(ctx, hb, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Outcomes) != 1 || r.Outcomes[0].Verdict != "renewed" {
		t.Fatalf("expected renewed outcome: %+v", r.Outcomes)
	}
	sn, err := s.Snapshot(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(sn.Leases) != 1 || sn.Leases[0].PlacementID != "p1" {
		t.Fatalf("expected re-inserted lease in snapshot: %+v", sn.Leases)
	}
}

// TestRenewReinsertsStartUnknownExpired: a launch whose outcome
// was unknown (START_UNKNOWN) and whose lease expired during a blip comes back
// alive under its own placement id. It is renewed like a RUNNING one: one lease,
// verdict renewed (the API then settles it RUNNING). Before, it read orphan and
// its seat stayed fenced forever. A unit naming another placement is still not
// reconciled into it, and an absent START_UNKNOWN is neither reported absent nor
// settled by the store (absence is reported for expired RUNNING operations only).
func TestRenewReinsertsStartUnknownExpired(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	for _, id := range []string{"p1", "p2"} {
		mustCreate(t, s, id, model.PlQueued, t0)
		if _, err := s.Acquire(ctx, "node-1", id, "holder", "job-"+id+".scope", t0); err != nil {
			t.Fatal(err)
		}
		forceState(t, s, id, model.PlStartUnknown)
	}
	now := t0.Add(model.LeaseTTL + time.Second)
	if ex, err := s.Expire(ctx, now); err != nil || len(ex) != 2 {
		t.Fatalf("expire: %+v %v", ex, err)
	}
	hb := agent.Heartbeat{
		Hid: "node-1",
		Units: []agent.UnitState{
			{Unit: "job-p1.scope", PlacementID: "p1", Active: true},
			{Unit: "job-p2.scope", PlacementID: "p-other", Active: true},
		},
	}
	r, err := s.Renew(ctx, hb, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	verdict := map[string]string{}
	for _, oc := range r.Outcomes {
		verdict[oc.Unit] = oc.Verdict
	}
	if verdict["job-p1.scope"] != "renewed" {
		t.Fatalf("expired START_UNKNOWN with a matching unit must renew: %+v", r.Outcomes)
	}
	if verdict["job-p2.scope"] != "orphan" {
		t.Fatalf("a unit naming another placement must not renew p2: %+v", r.Outcomes)
	}
	sn, err := s.Snapshot(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(sn.Leases) != 1 || sn.Leases[0].PlacementID != "p1" {
		t.Fatalf("one re-inserted lease for p1: %+v", sn.Leases)
	}
	if p, err := s.Placement(ctx, "p2"); err != nil || p.State != model.PlStartUnknown {
		t.Fatalf("p2 untouched by the store: %v %v", p.State, err)
	}
	// p2's unit is gone on the next inventory: not reported absent, not settled.
	r, err = s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Units: []agent.UnitState{{Unit: "job-p1.scope", PlacementID: "p1", Active: true}}}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Absent) != 0 {
		t.Fatalf("an expired START_UNKNOWN is never reported absent: %+v", r.Absent)
	}
	if p, _ := s.Placement(ctx, "p2"); p.State != model.PlStartUnknown {
		t.Fatalf("the store must not settle an absent START_UNKNOWN: %s", p.State)
	}
}
