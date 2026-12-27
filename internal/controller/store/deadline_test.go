package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// RenewDeadline only moves a RUNNING agent's deadline later.
func TestRenewDeadline(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustCreate(t, s, "pd-job", model.PlQueued, t0)
	forceState(t, s, "pd-job", model.PlRunning)
	mustCreate(t, s, "pd-ag", model.PlQueued, t0)
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET kind=? WHERE placement_id=?`, agent.KindAgent, "pd-ag"); err != nil {
		t.Fatal(err)
	}
	cur := t0.Add(12 * time.Hour)
	at := cur.Add(time.Hour)

	if err := s.RenewDeadline(ctx, "pd-none", at, cur); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := s.RenewDeadline(ctx, "pd-ag", at, cur); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("queued agent: %v", err)
	}
	if err := s.RenewDeadline(ctx, "pd-job", at, cur); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("running job: %v", err)
	}
	forceState(t, s, "pd-ag", model.PlRunning)
	if err := s.RenewDeadline(ctx, "pd-ag", cur, cur); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("not later than after: %v", err)
	}
	if err := s.RenewDeadline(ctx, "pd-ag", at, cur); err != nil {
		t.Fatal(err)
	}
	p, err := s.Placement(ctx, "pd-ag")
	if err != nil || p.DeadlineAt == nil || !p.DeadlineAt.Equal(at) {
		t.Fatalf("stored %v %v", p.DeadlineAt, err)
	}
	// A racing renewal that read the old deadline cannot move it back.
	if err := s.RenewDeadline(ctx, "pd-ag", cur.Add(30*time.Minute), cur); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("earlier than stored: %v", err)
	}
	if err := s.RenewDeadline(ctx, "pd-ag", at.Add(time.Hour), at); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Placement(ctx, "pd-ag"); !p.DeadlineAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("second renewal %v", p.DeadlineAt)
	}
}

// A file without deadline_at is migrated on Open, idempotently.
func TestDeadlineColumnMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fcp.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`ALTER TABLE fleet_placements DROP COLUMN deadline_at`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, "pm1", model.PlQueued, t0)
	if p, err := s.Placement(ctx, "pm1"); err != nil || p.DeadlineAt != nil {
		t.Fatalf("%v %v", p.DeadlineAt, err)
	}
	_ = s.Close()
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()
}

// BeginDeadlineStop re-checks the row in its transaction (review).
func TestBeginDeadlineStop(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustCreate(t, s, "pb-ag", model.PlQueued, t0)
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET kind=?, state=?, hid=?, started_at=? WHERE placement_id=?`,
		agent.KindAgent, model.PlRunning, "node-1", ts(t0), "pb-ag"); err != nil {
		t.Fatal(err)
	}
	sb := model.StopBlock{State: model.StopRequested, GraceS: 60, RequestedBy: model.SessionDeadlineRequester, RequestedAt: t0, DeadlineAt: t0.Add(2 * time.Minute)}
	due := t0.Add(12 * time.Hour)
	if err := s.BeginDeadlineStop(ctx, "pb-ag", sb, due.Add(-time.Second)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("not yet due: %v", err)
	}
	// Renewed: no longer due at 12 h.
	if err := s.RenewDeadline(ctx, "pb-ag", due.Add(time.Hour), due); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDeadlineStop(ctx, "pb-ag", sb, due); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("renewed: %v", err)
	}
	if err := s.BeginDeadlineStop(ctx, "pb-ag", sb, due.Add(time.Hour)); err != nil {
		t.Fatalf("due: %v", err)
	}
	// It now carries a stop: neither a second deadline stop nor a renewal.
	if err := s.BeginDeadlineStop(ctx, "pb-ag", sb, due.Add(2*time.Hour)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("second: %v", err)
	}
	if err := s.RenewDeadline(ctx, "pb-ag", due.Add(5*time.Hour), due.Add(time.Hour)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("renew with a stop block: %v", err)
	}
	if err := s.BeginDeadlineStop(ctx, "pb-none", sb, due); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	mustCreate(t, s, "pb-job", model.PlQueued, t0)
	forceState(t, s, "pb-job", model.PlRunning)
	if err := s.BeginDeadlineStop(ctx, "pb-job", sb, due.Add(time.Hour)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("job: %v", err)
	}
}
