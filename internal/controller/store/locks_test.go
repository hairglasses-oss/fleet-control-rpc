package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func lockedPlacement(id, repo string, chosen string) model.Placement {
	p := newPlacement(id, model.PlQueued, t0)
	p.Request.LockRepo = repo
	p.Decision.Chosen = chosen
	return p
}

func holder(t *testing.T, s *Store, repo string, now time.Time) string {
	t.Helper()
	h, err := s.RepoLockHolder(context.Background(), repo, now)
	if err != nil {
		t.Fatalf("RepoLockHolder: %v", err)
	}
	return h
}

func TestRepoLockHolder(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)

	if h := holder(t, s, "repo-a", t0); h != "" {
		t.Fatalf("empty store holder = %q", h)
	}
	if h := holder(t, s, "", t0); h != "" {
		t.Fatalf("empty repo name holder = %q", h)
	}
	// In flight (QUEUED, no lease yet) holds the lock.
	if err := s.CreatePlacement(ctx, lockedPlacement("pa", "repo-a", "node-1")); err != nil {
		t.Fatal(err)
	}
	if h := holder(t, s, "repo-a", t0); h != "pa" {
		t.Fatalf("in-flight holder = %q", h)
	}
	// A different repo is unaffected.
	if h := holder(t, s, "repo-b", t0); h != "" {
		t.Fatalf("other repo holder = %q", h)
	}
	// A refused placement (no chosen host) never holds a lock.
	if err := s.CreatePlacement(ctx, lockedPlacement("pr", "repo-r", "")); err != nil {
		t.Fatal(err)
	}
	if h := holder(t, s, "repo-r", t0); h != "" {
		t.Fatalf("refused placement holds lock: %q", h)
	}
	// Leased and fresh: still held.
	if _, err := s.Acquire(ctx, "node-1", "pa", "h", "job-pa.scope", t0); err != nil {
		t.Fatal(err)
	}
	if h := holder(t, s, "repo-a", t0.Add(30*time.Second)); h != "pa" {
		t.Fatalf("leased holder = %q", h)
	}
	// Lease past ttl frees the lock even before Expire sweeps it.
	late := t0.Add(model.LeaseTTL + time.Second)
	if h := holder(t, s, "repo-a", late); h != "" {
		t.Fatalf("expired-unswept lease still holds: %q", h)
	}
	// ...and after the sweep (lease moved to history, placement untouched).
	if _, err := s.Expire(ctx, late); err != nil {
		t.Fatal(err)
	}
	if h := holder(t, s, "repo-a", late); h != "" {
		t.Fatalf("expired-swept lease still holds: %q", h)
	}
}

func TestRepoLockReleasedOnCompletion(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)
	if err := s.CreatePlacement(ctx, lockedPlacement("pa", "repo-a", "node-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(ctx, "node-1", "pa", "h", "job-pa.scope", t0); err != nil {
		t.Fatal(err)
	}
	if h := holder(t, s, "repo-a", t0); h != "pa" {
		t.Fatalf("holder = %q", h)
	}
	if err := s.Release(ctx, "pa", "exited", nil, t0); err != nil {
		t.Fatal(err)
	}
	if h := holder(t, s, "repo-a", t0); h != "" {
		t.Fatalf("lock held after completion: %q", h)
	}
}
