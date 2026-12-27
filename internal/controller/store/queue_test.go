package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func queuedPlacement(id, repo string, attempts int) model.Placement {
	p := newPlacement(id, model.PlQueued, t0)
	p.Request.LockRepo = repo
	p.Request.MaxWaitS = 600
	p.Queue = &model.QueueBlock{
		EnqueuedAt: t0, Deadline: t0.Add(600 * time.Second), Attempts: attempts,
		NextAttemptAt: t0.Add(60 * time.Second), LastReason: "no eligible host",
	}
	return p
}

func TestQueueBlockRoundTripAndUpdateGuard(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.CreatePlacement(ctx, queuedPlacement("pq", "repo-q", 1)); err != nil {
		t.Fatal(err)
	}
	got, err := s.Placement(ctx, "pq")
	if err != nil || got.Queue == nil || got.Queue.Attempts != 1 || got.Queue.LastReason != "no eligible host" || got.Request.MaxWaitS != 600 {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	if !got.Queue.Deadline.Equal(t0.Add(600 * time.Second)) {
		t.Errorf("deadline %v", got.Queue.Deadline)
	}

	// A queued row with no chosen host holds no lock:repo.
	if h := holder(t, s, "repo-q", t0); h != "" {
		t.Fatalf("queued, unplaced row holds lock: %q", h)
	}

	q := *got.Queue
	q.Attempts = 2
	dec := model.Decision{At: t0, Chosen: "node-1", Reason: "claimed"}
	// A stale reader (wrong attempts) is refused: the claim guard.
	if err := s.UpdateQueue(ctx, "pq", 7, q, &dec); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale claim: %v, want ErrConflict", err)
	}
	if err := s.UpdateQueue(ctx, "pq", 1, q, &dec); err != nil {
		t.Fatalf("claim: %v", err)
	}
	// The same claim a second time loses: attempts moved on.
	if err := s.UpdateQueue(ctx, "pq", 1, q, &dec); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("second claim: %v, want ErrConflict", err)
	}
	// With a chosen host the in-flight row holds the lock until it is unplaced.
	if h := holder(t, s, "repo-q", t0); h != "pq" {
		t.Fatalf("placed queued row holder %q", h)
	}
	un := model.Decision{At: t0, Reason: "miss"}
	if err := s.UpdateQueue(ctx, "pq", 2, q, &un); err != nil {
		t.Fatal(err)
	}
	if h := holder(t, s, "repo-q", t0); h != "" {
		t.Fatalf("unplaced again but holder %q", h)
	}
	if err := s.UpdateQueue(ctx, "nope", 1, q, nil); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("missing row: %v", err)
	}
	// A row without a queue block cannot be claimed.
	mustCreate(t, s, "plain", model.PlQueued, t0)
	if err := s.UpdateQueue(ctx, "plain", 0, q, nil); !errors.Is(err, model.ErrConflict) {
		t.Errorf("plain row: %v", err)
	}
}

func TestEndQueued(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.CreatePlacement(ctx, queuedPlacement("pc", "", 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.EndQueued(ctx, "pc", model.PlCancelled, "cancelled", t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Placement(ctx, "pc")
	if p.State != model.PlCancelled || p.EndedAt == nil || p.Queue.EndedReason != "cancelled" {
		t.Errorf("after cancel: %+v queue=%+v", p, p.Queue)
	}
	// Not QUEUED any more: refused, and the error names the state.
	err := s.EndQueued(ctx, "pc", model.PlFailed, "queue_timeout", t0)
	if !errors.Is(err, model.ErrBadState) {
		t.Fatalf("second end: %v", err)
	}
	// A RESERVED placement is never ended by the queue.
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "pr", t0)
	if err := s.EndQueued(ctx, "pr", model.PlCancelled, "cancelled", t0); !errors.Is(err, model.ErrBadState) {
		t.Errorf("reserved: %v", err)
	}
	if err := s.EndQueued(ctx, "pc", model.PlRunning, "x", t0); !errors.Is(err, model.ErrBadState) {
		t.Errorf("bad target state: %v", err)
	}
}

// A controller built before queue_json existed leaves the column alone: its
// statements name every column they use, so they keep working on a file that
// has it, and a QUEUED row it wrote reads back with no queue block.
func TestQueueColumnMigrationAndOldStatements(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fcp.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`ALTER TABLE fleet_placements DROP COLUMN queue_json`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(ctx, path) // migrates the column back in
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreatePlacement(ctx, queuedPlacement("pm", "", 1)); err != nil {
		t.Fatalf("create after migration: %v", err)
	}
	// What an older controller writes and reads (no queue_json anywhere).
	if _, err := s.db.Exec(`INSERT INTO fleet_placements (placement_id, kind, request_json, hid, slot_index, unit,
 account_run_id, state, decision_json, launch_json, created_at, started_at, ended_at, exit_code)
VALUES ('old','job','{"schema":"fleet.run.v1","kind":"job","cmd":["x"],"holder":"h"}',NULL,NULL,NULL,NULL,'QUEUED','{"at":"2026-11-07T12:00:00Z","candidates":[],"reason":"old"}',NULL,'2026-11-07T12:00:00.000000000Z',NULL,NULL,NULL)`); err != nil {
		t.Fatalf("old-style insert: %v", err)
	}
	var state string
	if err := s.db.QueryRow(`SELECT placement_id, kind, request_json, hid, slot_index, unit, account_run_id, state,
 decision_json, launch_json, created_at, started_at, ended_at, exit_code FROM fleet_placements WHERE placement_id='old'`).
		Scan(new(string), new(string), new(string), new(any), new(any), new(any), new(any), &state, new(string), new(any), new(string), new(any), new(any), new(any)); err != nil || state != model.PlQueued {
		t.Fatalf("old-style select: %v %q", err, state)
	}
	got, err := s.Placement(ctx, "old")
	if err != nil || got.Queue != nil || got.Request.MaxWaitS != 0 {
		t.Fatalf("old row read by the new store: %+v %v", got, err)
	}
	// Opening a second time is idempotent.
	_ = s.Close()
	if s, err = Open(ctx, path); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
}
