package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func sp(s string) *string       { return &s }
func fp(f float64) *float64     { return &f }
func ip64(i int64) *int64       { return &i }
func tp(t time.Time) *time.Time { return &t }

func TestLedgerUpsertAndOrder(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if got, err := s.Ledger(ctx, 0); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty ledger = %#v, %v", got, err)
	}
	if err := s.InsertLedger(ctx, model.LedgerRow{}); err == nil {
		t.Fatal("empty placement id accepted")
	}

	exit := 3
	full := model.LedgerRow{
		PlacementID: "p-full", Kind: "job", Hid: "node-1", Unit: "job-p-full.scope",
		AccountSlot: sp("slot-04"), StartedAt: tp(t0), EndedAt: tp(t0.Add(time.Hour)), ExitCode: &exit,
		CPUSeconds: fp(12.5), PeakRSSBytes: ip64(1 << 30), IOBytes: ip64(4096), HostRateUSDH: fp(0.45),
		ModelSpendUSD: fp(1.25), CostUSD: fp(1.7), CPUClass: sp("perf"), MemClass: sp("l"), GPUClass: sp("none"),
		HostClass: sp("alwayson"), NetClass: sp("direct"), Requester: sp("node-2/sess-b"), BudgetUSD: fp(10),
		Preempted: true, PreemptedBy: sp("agent-p9"), StClasses: []string{"st.local", "st.shared"},
	}
	if err := s.InsertLedger(ctx, full); err != nil {
		t.Fatal(err)
	}
	// Minimal row: every nullable field stays nil.
	if err := s.InsertLedger(ctx, model.LedgerRow{PlacementID: "p-min", Kind: "agent", Hid: "node-2", Unit: "agent-p-min.scope"}); err != nil {
		t.Fatal(err)
	}
	// Older ended_at and a newer one.
	if err := s.InsertLedger(ctx, model.LedgerRow{PlacementID: "p-old", Kind: "job", Hid: "node-1", Unit: "u1", EndedAt: tp(t0.Add(-time.Hour))}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLedger(ctx, model.LedgerRow{PlacementID: "p-new", Kind: "job", Hid: "node-1", Unit: "u2", EndedAt: tp(t0.Add(2 * time.Hour))}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLedger(ctx, model.LedgerRow{PlacementID: "p-min2", Kind: "job", Hid: "node-1", Unit: "u3"}); err != nil {
		t.Fatal(err)
	}

	rows, err := s.Ledger(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	order := ""
	for _, r := range rows {
		order += r.PlacementID + " "
	}
	if order != "p-new p-full p-old p-min p-min2 " {
		t.Fatalf("order = %s", order)
	}
	if lim, _ := s.Ledger(ctx, 2); len(lim) != 2 || lim[0].PlacementID != "p-new" || lim[1].PlacementID != "p-full" {
		t.Fatalf("limit 2 = %+v", lim)
	}
	if def, _ := s.Ledger(ctx, -1); len(def) != 5 {
		t.Fatalf("default limit returned %d", len(def))
	}

	f := rows[1]
	if f.Kind != "job" || f.Hid != "node-1" || f.Unit != "job-p-full.scope" || *f.AccountSlot != "slot-04" ||
		!f.StartedAt.Equal(t0) || !f.EndedAt.Equal(t0.Add(time.Hour)) || *f.ExitCode != 3 || *f.CPUSeconds != 12.5 ||
		*f.PeakRSSBytes != 1<<30 || *f.IOBytes != 4096 || *f.HostRateUSDH != 0.45 || *f.ModelSpendUSD != 1.25 || *f.CostUSD != 1.7 ||
		*f.CPUClass != "perf" || *f.MemClass != "l" || *f.GPUClass != "none" || *f.HostClass != "alwayson" || *f.NetClass != "direct" ||
		*f.Requester != "node-2/sess-b" || *f.BudgetUSD != 10 || !f.Preempted || *f.PreemptedBy != "agent-p9" ||
		len(f.StClasses) != 2 || f.StClasses[1] != "st.shared" {
		t.Fatalf("full row = %+v", f)
	}
	m := rows[3]
	if m.PlacementID != "p-min" || m.AccountSlot != nil || m.StartedAt != nil || m.EndedAt != nil || m.ExitCode != nil ||
		m.CPUSeconds != nil || m.PeakRSSBytes != nil || m.IOBytes != nil || m.HostRateUSDH != nil || m.ModelSpendUSD != nil ||
		m.CostUSD != nil || m.CPUClass != nil || m.MemClass != nil || m.GPUClass != nil || m.HostClass != nil || m.NetClass != nil ||
		m.Requester != nil || m.BudgetUSD != nil || m.Preempted || m.PreemptedBy != nil || m.StClasses == nil || len(m.StClasses) != 0 {
		t.Fatalf("minimal row = %+v", m)
	}

	// Replay preserves known values and original identity; no second row.
	upd := full
	upd.Kind = "agent"
	upd.CostUSD = fp(9.99)
	upd.AccountSlot = nil
	upd.Preempted = false
	upd.PreemptedBy = nil
	upd.StClasses = nil
	upd.EndedAt = tp(t0.Add(-2 * time.Hour))
	if err := s.InsertLedger(ctx, upd); err != nil {
		t.Fatal(err)
	}
	rows, _ = s.Ledger(ctx, 10)
	if len(rows) != 5 {
		t.Fatalf("upsert created a row: %d", len(rows))
	}
	var got model.LedgerRow
	for _, r := range rows {
		if r.PlacementID == "p-full" {
			got = r
		}
	}
	if got.Kind != "job" || *got.CostUSD != 1.7 || got.AccountSlot == nil || !got.Preempted || got.PreemptedBy == nil || len(got.StClasses) != 2 || !got.EndedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("replay changed row: %+v", got)
	}
	if rows[1].PlacementID != "p-full" {
		t.Fatal("replay changed ordering")
	}
}
