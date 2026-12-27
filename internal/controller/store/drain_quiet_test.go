package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func ptrBool(b bool) *bool { return &b }

func quietOf(t *testing.T, s *Store, hid string) model.Host {
	t.Helper()
	h, err := s.Host(context.Background(), hid)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestMigrateStateNotifyIdempotent: a table created before state_notify gains
// the column once, existing rows read as "notify" (the default), and a second
// migrateHosts is a no-op.
func TestMigrateStateNotifyIdempotent(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	// Rebuild the pre-change shape: drop the column the migration added.
	if _, err := s.db.Exec(`ALTER TABLE fleet_hosts DROP COLUMN state_notify`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := migrateHosts(ctx, s.db); err != nil {
			t.Fatalf("migrateHosts run %d: %v", i, err)
		}
	}
	var n, def int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('fleet_hosts') WHERE name='state_notify'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("state_notify columns = %d err %v, want 1", n, err)
	}
	if err := s.db.QueryRow(`SELECT state_notify FROM fleet_hosts WHERE hid='node-1'`).Scan(&def); err != nil || def != 1 {
		t.Fatalf("existing row state_notify = %d err %v, want 1", def, err)
	}
	if quietOf(t, s, "node-1").QuietDrain {
		t.Error("an existing host reads as quiet after migration")
	}
}

func TestSetHostDrainQuietAndReset(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	if err := s.SetHostState(ctx, "node-1", model.HostActive, "verified", t0); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(time.Minute)
	if err := s.SetHostDrain(ctx, "node-1", "overloaded", ptrBool(false), t1); err != nil {
		t.Fatal(err)
	}
	h := quietOf(t, s, "node-1")
	if h.State != model.HostDraining || !h.QuietDrain || h.StateReason != "overloaded" || !h.StateSince.Equal(t1) {
		t.Fatalf("after quiet drain: %+v", h)
	}

	// Re-drain with no notify: nothing changes.
	t2 := t1.Add(time.Minute)
	if err := s.SetHostDrain(ctx, "node-1", "other", nil, t2); err != nil {
		t.Fatal(err)
	}
	if h = quietOf(t, s, "node-1"); !h.QuietDrain || h.StateReason != "overloaded" || !h.StateSince.Equal(t1) {
		t.Fatalf("re-drain without notify changed the host: %+v", h)
	}
	// Re-drain with notify true: only the flag flips.
	if err := s.SetHostDrain(ctx, "node-1", "other", ptrBool(true), t2); err != nil {
		t.Fatal(err)
	}
	if h = quietOf(t, s, "node-1"); h.QuietDrain || h.StateReason != "overloaded" || !h.StateSince.Equal(t1) {
		t.Fatalf("re-drain notify=true: %+v", h)
	}
	// ... and back to quiet, then every other transition resets it.
	if err := s.SetHostDrain(ctx, "node-1", "x", ptrBool(false), t2); err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{model.HostActive, model.HostMobile, model.HostOffline} {
		if err := s.SetHostDrain(ctx, "node-1", "x", ptrBool(false), t2); err != nil && !errors.Is(err, model.ErrBadState) {
			t.Fatal(err)
		}
		if err := s.SetHostState(ctx, "node-1", next, "t", t2); err != nil {
			t.Fatal(err)
		}
		if quietOf(t, s, "node-1").QuietDrain {
			t.Errorf("quiet flag survived a transition to %s", next)
		}
		if err := s.SetHostState(ctx, "node-1", model.HostActive, "back", t2); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSetHostDrainRefusesOtherStatesAndUnknownHost(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1") // unverified
	if err := s.SetHostDrain(ctx, "node-1", "x", nil, t0); !errors.Is(err, model.ErrBadState) {
		t.Errorf("unverified: %v", err)
	}
	if err := s.SetHostDrain(ctx, "nope", "x", nil, t0); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	if h := quietOf(t, s, "node-1"); h.State != model.HostUnverified {
		t.Errorf("state changed: %+v", h)
	}
}

// TestMarkOfflineAndHeartbeatResetQuietFlag: the two transitions that write
// state without SetHostState (the offline sweep and the heartbeat that
// returns an offline host to service) clear the quiet flag too, so a later
// drain starts from the default.
func TestMarkOfflineAndHeartbeatResetQuietFlag(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	if err := s.SetHostDrain(ctx, "node-1", "x", ptrBool(false), t0); err != nil {
		t.Fatal(err)
	}
	late := t0.Add(model.HostOfflineAfter + time.Minute)
	if _, err := s.MarkOffline(ctx, late); err != nil {
		t.Fatal(err)
	}
	h := quietOf(t, s, "node-1")
	if h.State != model.HostOffline || h.QuietDrain {
		t.Fatalf("after MarkOffline: %+v", h)
	}
	// Force the flag back to quiet to prove the heartbeat path resets it itself.
	if _, err := s.db.Exec(`UPDATE fleet_hosts SET state_notify=0 WHERE hid='node-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1"}, late.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if h = quietOf(t, s, "node-1"); h.State != model.HostActive || h.QuietDrain {
		t.Fatalf("after heartbeat: %+v", h)
	}
}
