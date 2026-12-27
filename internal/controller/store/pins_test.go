package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// A retired seat that is free (its lease was released) must never be leased:
// Acquire's `s.retired=0` filter is the only thing keeping it out, because the
// retired row survives until the next ApplyHostReport prunes it.
func TestAcquireNeverLeasesFreeRetiredSeat(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)
	mustAcquire(t, s, "node-1", "p0", t0)
	mustAcquire(t, s, "node-1", "p1", t0)
	l2 := mustAcquire(t, s, "node-1", "p2", t0)
	if l2.SlotIndex != 2 {
		t.Fatalf("p2 slot = %d", l2.SlotIndex)
	}

	// Shrink to 2: slot 2 is leased, so it is retired and kept.
	if err := s.ApplyHostReport(ctx, report("node-1", model.TagAgentHost, 2, t0.Add(time.Minute)), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Free the retired slot's lease. No ApplyHostReport runs after this, so the
	// retired row is still present and unleased.
	if err := s.Release(ctx, "p2", "exited", nil, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	sn, err := s.Snapshot(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(sn.Seats) != 3 || !sn.Seats[2].Retired || len(sn.Leases) != 2 {
		t.Fatalf("precondition: seats=%+v leases=%d", sn.Seats, len(sn.Leases))
	}

	mustCreate(t, s, "p3", model.PlQueued, t0)
	if _, err := s.Acquire(ctx, "node-1", "p3", "h", "job-p3.scope", t0.Add(3*time.Minute)); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("free retired seat was leased, err = %v", err)
	}
	p, err := s.Placement(ctx, "p3")
	if err != nil {
		t.Fatal(err)
	}
	if p.State != model.PlQueued || p.Hid != "" || p.SlotIndex != nil {
		t.Fatalf("p3 changed by failed acquire: %+v", p)
	}
}

// Placements and Ledger fall back to a 200-row limit when limit <= 0.
func TestPlacementsAndLedgerDefaultLimit200(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	const n = 205
	for i := 0; i < n; i++ {
		mustCreate(t, s, fmt.Sprintf("p%03d", i), model.PlQueued, t0.Add(time.Duration(i)*time.Second))
		err := s.InsertLedger(ctx, model.LedgerRow{
			PlacementID: fmt.Sprintf("l%03d", i), Kind: "job", Hid: "node-1", Unit: "u",
			EndedAt: tp(t0.Add(time.Duration(i) * time.Second)),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, lim := range []int{0, -1} {
		ps, err := s.Placements(ctx, nil, lim)
		if err != nil {
			t.Fatal(err)
		}
		if len(ps) != 200 {
			t.Fatalf("Placements(limit=%d) returned %d rows, want 200", lim, len(ps))
		}
		rows, err := s.Ledger(ctx, lim)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 200 {
			t.Fatalf("Ledger(limit=%d) returned %d rows, want 200", lim, len(rows))
		}
	}
	// An explicit larger limit is honoured, so 200 is a default, not a cap.
	ps, _ := s.Placements(ctx, nil, 1000)
	rows, _ := s.Ledger(ctx, 1000)
	if len(ps) != n || len(rows) != n {
		t.Fatalf("explicit limit 1000: placements=%d ledger=%d, want %d", len(ps), len(rows), n)
	}
}

// Release stores the exit code it is given, in the placement row and as read
// back through Placement.
func TestReleaseStoresExitCode(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "x7", t0)
	if err := s.SetPlacementState(ctx, "x7", model.PlLaunching, t0, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlacementState(ctx, "x7", model.PlRunning, t0, nil); err != nil {
		t.Fatal(err)
	}
	code := 7
	if err := s.Release(ctx, "x7", "failed", &code, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	p, err := s.Placement(ctx, "x7")
	if err != nil {
		t.Fatal(err)
	}
	if p.ExitCode == nil || *p.ExitCode != 7 {
		t.Fatalf("exit code = %v, want 7", p.ExitCode)
	}
	var raw int
	if err := s.DB().QueryRow(`SELECT exit_code FROM fleet_placements WHERE placement_id='x7'`).Scan(&raw); err != nil || raw != 7 {
		t.Fatalf("raw exit_code = %d, %v", raw, err)
	}
}
