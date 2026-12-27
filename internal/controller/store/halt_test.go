package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestHaltRaiseClearReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fcp.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if rec, err := s.HaltState(ctx); err != nil || rec != nil {
		t.Fatalf("fresh store: %+v %v, want nil nil", rec, err)
	}
	if was, err := s.ClearHalt(ctx, "node-1", t0); err != nil || was {
		t.Fatalf("clear with nothing raised: %v %v", was, err)
	}
	rec := model.HaltRecord{Reason: "drill", RaisedBy: "studio-host", RaisedAt: t0, ExpiresAt: t0.Add(time.Hour)}
	if err := s.RaiseHalt(ctx, rec); err != nil {
		t.Fatal(err)
	}
	// Reopen: the table migration is idempotent and the row survives.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.HaltState(ctx)
	if err != nil || got == nil || got.Reason != "drill" || got.RaisedBy != "studio-host" || !got.ExpiresAt.Equal(rec.ExpiresAt) || !got.Active(t0) {
		t.Fatalf("after reopen: %+v %v", got, err)
	}
	if got.Active(t0.Add(time.Hour)) {
		t.Fatal("a HALT must not be active at its expiry")
	}
	if was, err := s.ClearHalt(ctx, "node-2", t0.Add(time.Minute)); err != nil || !was {
		t.Fatalf("clear: %v %v", was, err)
	}
	got, _ = s.HaltState(ctx)
	if got.Active(t0.Add(time.Minute)) || got.ClearedAt == nil || got.ClearedBy != "node-2" {
		t.Fatalf("after clear: %+v", got)
	}
	if was, _ := s.ClearHalt(ctx, "node-2", t0.Add(2*time.Minute)); was {
		t.Fatal("a second clear must report nothing was in force")
	}
	// A raise after a clear replaces the record and is in force again.
	rec.Reason, rec.RaisedAt, rec.ExpiresAt = "again", t0.Add(3*time.Minute), t0.Add(2*time.Hour)
	if err := s.RaiseHalt(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.HaltState(ctx); !got.Active(t0.Add(4*time.Minute)) || got.Reason != "again" || got.ClearedAt != nil {
		t.Fatalf("re-raise: %+v", got)
	}
	// An expired HALT cannot be cleared into "was in force".
	if was, _ := s.ClearHalt(ctx, "node-2", t0.Add(3*time.Hour)); was {
		t.Fatal("clearing an expired HALT must report nothing was in force")
	}
}
