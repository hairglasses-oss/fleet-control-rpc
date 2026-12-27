package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func provReport(at time.Time, name string, blk model.ProviderBlock) model.ProvidersBody {
	return model.ProvidersBody{Schema: model.SchemaProviders, ObservedAt: at, Providers: map[string]model.ProviderBlock{name: blk}}
}

func judgeOf(t *testing.T, s *Store, hid, name string, now time.Time) model.ProviderJudgment {
	t.Helper()
	all, err := s.AllProviders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var pr *model.ProviderRecord
	if rec, ok := all[hid]; ok {
		if p, ok := rec.Providers[name]; ok {
			pr = &p
		}
	}
	return model.JudgeProvider(pr, now)
}

func nullHandoff(id string, at time.Time) model.ProviderHandoff {
	return model.ProviderHandoff{ID: id, Reason: "usage_limit", ObservedAt: at}
}

// The signal lives in the real sqlite file: a reopen reads the same state,
// including a handoff with no reset epoch, and the retention rules still hold
// across the reopen.
func TestProvidersSurviveReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fcp.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ensure(t, s, "node-2")
	ensure(t, s, "node-1")
	if all, err := s.AllProviders(ctx); err != nil || len(all) != 0 {
		t.Fatalf("fresh store: %v %v", all, err)
	}
	reset := t0.Add(6 * time.Hour)
	body := model.ProvidersBody{Schema: model.SchemaProviders, ObservedAt: t0, Providers: map[string]model.ProviderBlock{
		"codex": {
			Slots:    []model.ProviderSlot{{Slot: "codex-acct-01", State: model.SlotWalled, ObservedAt: t0}},
			Handoffs: []model.ProviderHandoff{nullHandoff("h-null", t0), {ID: "h-reset", Reason: "usage_limit", ResetEpoch: pi64(reset.Unix()), ObservedAt: t0}},
		},
		"claude": {Slots: []model.ProviderSlot{{Slot: "acct-04", State: model.SlotOK, ObservedAt: t0}}},
	}}
	if err := s.PutProviders(ctx, "node-2", body, t0); err != nil {
		t.Fatal(err)
	}
	if j := judgeOf(t, s, "node-2", "codex", t0); j.State != model.ProviderWalled {
		t.Fatalf("before reopen: %+v", j)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(ctx, path); err != nil { // the migration is idempotent
		t.Fatal(err)
	}
	defer s.Close()
	now := t0.Add(30 * 24 * time.Hour)
	if j := judgeOf(t, s, "node-2", "codex", t0.Add(time.Minute)); j.State != model.ProviderWalled || j.Until != nil {
		t.Fatalf("after reopen: %+v, want walled with no known end (the null handoff)", j)
	}
	if j := judgeOf(t, s, "node-2", "codex", now); j.State != model.ProviderWalled {
		t.Fatalf("30 days after reopen: %+v, want walled (null handoff never ages out)", j)
	}
	if j := judgeOf(t, s, "node-2", "claude", t0); j.State != model.ProviderOK {
		t.Fatalf("claude after reopen: %+v", j)
	}
	if j := judgeOf(t, s, "node-1", "codex", t0); j.State != model.ProviderUnknown {
		t.Fatalf("never-reported host: %+v", j)
	}
	// A later report from the reopened store that omits the handoffs keeps them.
	t1 := t0.Add(time.Hour)
	if err := s.PutProviders(ctx, "node-2", provReport(t1, "codex", model.ProviderBlock{Slots: []model.ProviderSlot{{Slot: "codex-acct-01", State: model.SlotUnknown, ObservedAt: t1}}}), t1); err != nil {
		t.Fatal(err)
	}
	// Only the retained handoffs can make this walled: the slot says UNKNOWN.
	if j := judgeOf(t, s, "node-2", "codex", t1); j.State != model.ProviderWalled || !strings.Contains(j.Reason, "2 active handoff") {
		t.Fatalf("after an omitting report: %+v", j)
	}
	// A later OK read clears both handoffs; the cleared state also survives a reopen.
	t2 := t1.Add(time.Hour)
	if err := s.PutProviders(ctx, "node-2", provReport(t2, "codex", model.ProviderBlock{Slots: []model.ProviderSlot{{Slot: "codex-acct-01", State: model.SlotOK, ObservedAt: t2}}}), t2); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if j := judgeOf(t, s, "node-2", "codex", t2); j.State != model.ProviderOK {
		t.Fatalf("after the OK read and a second reopen: %+v, want ok", j)
	}
}

func pi64(v int64) *int64 { return &v }

// The migration is additive: a controller build without it opens the same
// database and never touches the table (rollback safe), and the table is the
// only thing added.
func TestProvidersMigrationIsAdditive(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	var name string
	if err := s.DB().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='fleet_host_providers'`).Scan(&name); err != nil {
		t.Fatalf("fleet_host_providers missing: %v", err)
	}
	var cols int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('fleet_host_providers')`).Scan(&cols); err != nil || cols != 3 {
		t.Fatalf("columns %d %v, want 3", cols, err)
	}
}

// A GET-side read never writes: AllProviders leaves the row byte-identical.
func TestAllProvidersDoesNotWrite(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-2")
	if err := s.PutProviders(ctx, "node-2", provReport(t0, "codex", model.ProviderBlock{Handoffs: []model.ProviderHandoff{nullHandoff("h1", t0)}}), t0); err != nil {
		t.Fatal(err)
	}
	var before, after string
	q := `SELECT doc_json || received_at FROM fleet_host_providers WHERE hid='node-2'`
	if err := s.DB().QueryRowContext(ctx, q).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.AllProviders(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DB().QueryRowContext(ctx, q).Scan(&after); err != nil || before != after {
		t.Fatalf("row changed by reads: %v", err)
	}
}
