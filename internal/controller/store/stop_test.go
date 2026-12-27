package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func stopBlock(at time.Time, grace int) model.StopBlock {
	return model.StopBlock{
		State: model.StopRequested, GraceS: grace, RequestedBy: "node-1", RequestedAt: at,
		DeadlineAt: at.Add(time.Duration(grace+60) * time.Second),
		Steps:      []model.StopStep{{Step: model.StopRequested, At: at}},
	}
}

func runningPlacement(t *testing.T, s *Store, id string) {
	t.Helper()
	ctx := context.Background()
	mustAcquire(t, s, "node-1", id, t0)
	if err := s.SetPlacementState(ctx, id, model.PlLaunching, t0, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlacementState(ctx, id, model.PlRunning, t0, nil); err != nil {
		t.Fatal(err)
	}
}

// BeginStop stores the block, refuses a second one while the first is in
// flight, and allows one after it ended or its deadline passed.
func TestBeginStopGuards(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)
	runningPlacement(t, s, "ps1")
	sb := stopBlock(t0, 60)
	if err := s.BeginStop(ctx, "ps1", sb, t0); err != nil {
		t.Fatal(err)
	}
	got, err := s.Placement(ctx, "ps1")
	if err != nil || got.Stop == nil || got.Stop.State != model.StopRequested || got.Stop.GraceS != 60 || len(got.Stop.Steps) != 1 {
		t.Fatalf("round trip %+v %v", got.Stop, err)
	}
	if err := s.BeginStop(ctx, "ps1", stopBlock(t0.Add(time.Second), 60), t0.Add(time.Second)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("second stop in flight: %v", err)
	}
	// UNKNOWN does not block a retry.
	sb.State = model.StopUnknown
	if err := s.UpdateStop(ctx, "ps1", sb); err != nil {
		t.Fatal(err)
	}
	sb2 := stopBlock(t0.Add(time.Minute), 30)
	if err := s.BeginStop(ctx, "ps1", sb2, t0.Add(time.Minute)); err != nil {
		t.Fatalf("retry after UNKNOWN: %v", err)
	}
	// The superseded stop can no longer write.
	sb.State = model.StopConfirmed
	if err := s.UpdateStop(ctx, "ps1", sb); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	// An in-flight block past its deadline (controller died mid-ladder) is takeover-able.
	sb3 := stopBlock(t0.Add(time.Hour), 10)
	if err := s.BeginStop(ctx, "ps1", sb3, t0.Add(time.Hour)); err != nil {
		t.Fatalf("takeover after deadline: %v", err)
	}
	if err := s.BeginStop(ctx, "ps1", stopBlock(t0.Add(2*time.Hour), 10), t0.Add(2*time.Hour)); err != nil {
		t.Fatalf("takeover after deadline: %v", err)
	}
}

func TestBeginStopStates(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)
	if err := s.BeginStop(ctx, "nope", stopBlock(t0, 60), t0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	mustCreate(t, s, "pq1", model.PlQueued, t0)
	if err := s.BeginStop(ctx, "pq1", stopBlock(t0, 60), t0); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("queued: %v", err)
	}
	mustAcquire(t, s, "node-1", "pr1", t0) // RESERVED
	if err := s.BeginStop(ctx, "pr1", stopBlock(t0, 60), t0); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("reserved: %v", err)
	}
	runningPlacement(t, s, "pe1")
	if err := s.Release(ctx, "pe1", "exited", nil, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginStop(ctx, "pe1", stopBlock(t0, 60), t0); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("terminal: %v", err)
	}
	// START_UNKNOWN and LAUNCHING are stoppable.
	for _, st := range []string{model.PlLaunching, model.PlStartUnknown} {
		runningPlacement(t, s, "px-"+st[:3])
		forceState(t, s, "px-"+st[:3], st)
		if err := s.BeginStop(ctx, "px-"+st[:3], stopBlock(t0, 60), t0); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
}

// A controller built before stop_json existed keeps working on a file that has
// it, and Open migrates the column back in.
func TestStopColumnMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fcp.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`ALTER TABLE fleet_placements DROP COLUMN stop_json`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustCreate(t, s, "pm1", model.PlQueued, t0)
	p, err := s.Placement(ctx, "pm1")
	if err != nil || p.Stop != nil {
		t.Fatalf("%+v %v", p.Stop, err)
	}
	// Idempotent.
	_ = s.Close()
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()
}
