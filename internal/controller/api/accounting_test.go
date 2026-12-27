package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestProviderSpendMappingLateReport(t *testing.T) {
	for _, tc := range []struct{ provider, slot, native string }{
		{"claude", "acct-01", `{"type":"result","session_id":"native-1","total_cost_usd":2.5}`},
		{"codex-1", "codex-acct-01", `{"threadUsage":{"threadId":"native-1","estimatedUsageUsdMicros":2500000}}`},
		{"codex-2", "codex-acct-02", `{"threadUsage":{"threadId":"native-1","estimatedUsageUsdMicros":2500000}}`},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			ctx := context.Background()
			r, st := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
			binding := accounting.Binding{Provider: tc.provider, AccountSlot: tc.slot, SessionID: "native-1"}
			request := runReq(func(m map[string]any) { m["spend_binding"] = binding })
			if w := r.do("POST", "/v1/run", addrNode1, request); w.Code != 201 {
				t.Fatalf("launch %d %s", w.Code, w.Body.String())
			}
			ps, _ := st.Placements(ctx, nil, 10)
			id := ps[0].PlacementID
			now := t0.Add(2 * time.Hour)
			r.srv.Now = func() time.Time { return now }
			if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2"}); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			rows, _ := st.Ledger(ctx, 10)
			if len(rows) != 1 || rows[0].CostUSD != nil {
				t.Fatal("missing spend became zero")
			}
			report := accounting.Report{Binding: binding, PlacementID: id, ObservedAt: now, Native: json.RawMessage(tc.native)}
			post := func(want int) {
				t.Helper()
				w := r.do("POST", "/v1/hosts/node-2/spend", addrNode2, report)
				if w.Code != want {
					t.Fatalf("spend got %d want %d: %s", w.Code, want, w.Body.String())
				}
			}
			post(204)
			rows, _ = st.Ledger(ctx, 10)
			if rows[0].CostUSD != nil {
				t.Fatal("nonfinal report became full total")
			}
			report.Final = true
			post(204)
			post(204)
			rows, _ = st.Ledger(ctx, 10)
			row := rows[0]
			if row.ModelSpendUSD == nil || *row.ModelSpendUSD != 2.5 || row.CostUSD == nil || math.Abs(*row.CostUSD-3.4) > 1e-9 || row.AccountSlot == nil || *row.AccountSlot != tc.slot || row.ProviderSessionID == nil || *row.ProviderSessionID != "native-1" || row.ModelSpendSource == nil {
				t.Fatalf("spend join missing: %+v", row)
			}
			report.SessionID = "wrong"
			post(400)
			report.SessionID = "native-1"
			if w := r.do("POST", "/v1/hosts/node-2/spend", addrNode1, report); w.Code != 403 {
				t.Fatal("wrong host accepted")
			}
			report.ObservedAt = t0
			post(204)
			rows, _ = st.Ledger(ctx, 10)
			if *rows[0].CostUSD != 3.4 {
				t.Fatal("old report changed total")
			}
			report.ObservedAt = now.Add(2 * time.Minute)
			post(409)
			// A second placement cannot bill the same native session again.
			if err := st.CreatePlacement(ctx, model.Placement{PlacementID: "duplicate-session", Kind: "agent", Request: model.Request{SpendBinding: &binding}, State: model.PlQueued, CreatedAt: now}); err == nil {
				t.Fatal("duplicate native session accepted")
			}
		})
	}
}

func TestJobExitReceiptAtomicReplayAfterExpiry(t *testing.T) {
	ctx := context.Background()
	r, st := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	artifact := "https://artifacts.example/build.log"
	if w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["kind"] = "job"; m["artifact_url"] = artifact })); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	ps, _ := st.Placements(ctx, nil, 10)
	p := ps[0]
	now := t0.Add(time.Hour)
	r.srv.Now = func() time.Time { return now }
	if _, err := st.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePlacement(ctx, model.Placement{PlacementID: "replacement", Kind: "job", State: model.PlQueued, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	replacement, err := st.Acquire(ctx, "node-2", "replacement", "other", "job-replacement.scope", now)
	if err != nil {
		t.Fatal(err)
	}
	// Absence may precede the durable receipt. Its observation time is superseded.
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", Units: []agent.UnitState{{Unit: "job-replacement.scope", Active: true, PlacementID: "replacement"}}}
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	cpu := 3.25
	rss, io := int64(4096), int64(8192)
	receipt := accounting.ExitReceipt{Schema: accounting.ExitSchema, PlacementID: p.PlacementID, Unit: p.Unit, StartedAt: t0, EndedAt: t0.Add(10 * time.Minute), ExitCode: 7, ArtifactURL: &artifact, CPUSeconds: &cpu, PeakRSSBytes: &rss, IOBytes: &io}
	hb.JobExits = []accounting.ExitReceipt{receipt}
	for range 2 {
		if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
			t.Fatalf("receipt %d %s", w.Code, w.Body.String())
		}
	}
	rows, err := st.Ledger(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ledger %+v %v", rows, err)
	}
	row := rows[0]
	if row.ExitCode == nil || *row.ExitCode != 7 || !row.EndedAt.Equal(receipt.EndedAt) || row.ArtifactURL == nil || *row.ArtifactURL != artifact || row.CPUSeconds == nil || *row.CPUSeconds != cpu || row.PeakRSSBytes == nil || *row.PeakRSSBytes != rss || row.IOBytes == nil || *row.IOBytes != io {
		t.Fatalf("exit receipt not persisted: %+v", row)
	}
	sn, _ := st.Snapshot(ctx, "node-2")
	if len(sn.Leases) != 1 || sn.Leases[0].PlacementID != replacement.PlacementID || sn.Leases[0].Epoch != replacement.Epoch {
		t.Fatal("replacement changed")
	}
	// A conflicting replay records nothing and is acknowledged as refused (it
	// can never record); it no longer fails the heartbeat with 409.
	hb.JobExits[0].ExitCode = 0
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 || !strings.Contains(w.Body.String(), `"job_exit_refused":["`+p.PlacementID+`"]`) {
		t.Fatal("conflicting replay not refused", w.Code, w.Body.String())
	}
	rows, _ = st.Ledger(ctx, 10)
	if *rows[0].ExitCode != 7 {
		t.Fatal("conflict changed ledger")
	}
	hb.JobExits[0] = receipt
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode1, hb); w.Code != 403 {
		t.Fatal("foreign host accepted")
	}
	// A database error rolls back all receipt effects, including lease release.
	if _, err := st.DB().Exec(`CREATE TRIGGER reject_exit BEFORE INSERT ON fleet_ledger BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	newReceipt := receipt
	newReceipt.PlacementID = "replacement"
	newReceipt.Unit = "job-replacement.scope"
	newReceipt.StartedAt = now
	newReceipt.EndedAt = now
	newReceipt.ArtifactURL = nil
	if err := st.SetPlacementState(ctx, "replacement", model.PlLaunching, now, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordJobExit(ctx, "node-2", newReceipt, nil, now); err == nil {
		t.Fatal("expected transaction failure")
	}
	sn, _ = st.Snapshot(ctx, "node-2")
	if len(sn.Leases) != 1 {
		t.Fatal("transaction failure released lease")
	}
}

func TestAccountingMetricsExportBounded(t *testing.T) {
	ctx := context.Background()
	r, st := realStoreRig(t, &fakeLauncher{})
	start := t0.Add(-time.Hour)
	cost, budget := 25.0, 10.0
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("secret-session-%03d", i)
		if err := st.CreatePlacement(ctx, model.Placement{PlacementID: id, Kind: "job", State: model.PlQueued, CreatedAt: start}); err != nil {
			t.Fatal(err)
		}
		if err := st.Release(ctx, id, "exited", nil, t0); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertLedger(ctx, model.LedgerRow{PlacementID: id, Kind: "job", Hid: "node-2", StartedAt: &start, EndedAt: &t0, CostUSD: &cost, ModelSpendUSD: &cost, BudgetUSD: &budget}); err != nil {
			t.Fatal(err)
		}
	}
	if w := r.do("GET", "/metrics", addrNode2, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "fleet_budget_breaches 100") || strings.Count(w.Body.String(), "fleet_session_usd_per_hour{session_slot=") != 64 || !strings.Contains(w.Body.String(), "fleet_session_slots_omitted 36") || !strings.Contains(w.Body.String(), `fleet_session_usd_per_hour{session_slot="0"} 25`) || strings.Contains(w.Body.String(), "secret-session") {
		t.Fatalf("export %d %s", w.Code, w.Body.String())
	}
	if w := r.do("GET", "/v1/accounting/sessions", addrNode2, nil); w.Code != 200 || strings.Count(w.Body.String(), "placement_id") != 64 {
		t.Fatal("missing slot identity view", w.Code)
	}
	if w := r.do("GET", "/metrics", "192.0.2.1:1234", nil); w.Code != 403 {
		t.Fatal("unauthenticated scrape accepted")
	}
}

func TestRunningSpendMetricsFreshness(t *testing.T) {
	ctx := context.Background()
	r, st := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	binding := accounting.Binding{Provider: "codex-1", AccountSlot: "codex-acct-01", SessionID: "running-thread"}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["spend_binding"] = binding; m["budget_usd"] = 1 })); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	ps, _ := st.Placements(ctx, nil, 1)
	now := t0.Add(time.Hour)
	r.srv.Now = func() time.Time { return now }
	report := accounting.Report{Binding: binding, PlacementID: ps[0].PlacementID, ObservedAt: now, Native: json.RawMessage(`{"threadUsage":{"threadId":"running-thread","estimatedUsageUsdMicros":2500000}}`)}
	if w := r.do("POST", "/v1/hosts/node-2/spend", addrNode2, report); w.Code != 204 {
		t.Fatal(w.Body.String())
	}
	if w := r.do("GET", "/metrics", addrNode2, nil); !strings.Contains(w.Body.String(), `fleet_session_usd_per_hour{session_slot="0"} 2.95`) || !strings.Contains(w.Body.String(), "fleet_budget_breaches 1") {
		t.Fatalf("running cost: %s", w.Body.String())
	}
	now = now.Add(16 * time.Minute)
	if w := r.do("GET", "/metrics", addrNode2, nil); !strings.Contains(w.Body.String(), `fleet_session_usd_per_hour{session_slot="0"} NaN`) || !strings.Contains(w.Body.String(), "fleet_cost_unknown 1") {
		t.Fatal("stale spend became current")
	}
	// Fresh wrapping of an empty native observation cannot freshen old dollars.
	report.ObservedAt = now
	report.Native = json.RawMessage(`{}`)
	if w := r.do("POST", "/v1/hosts/node-2/spend", addrNode2, report); w.Code != 204 {
		t.Fatal(w.Body.String())
	}
	if w := r.do("GET", "/metrics", addrNode2, nil); !strings.Contains(w.Body.String(), "fleet_cost_unknown 1") {
		t.Fatal("empty report freshened old dollars")
	}
}

// The launch spec must carry the bound session so the host agent can record it;
// an unbound request must not grow the field (older agents decode strictly).
func TestRunForwardsSpendBindingToLauncher(t *testing.T) {
	fl := &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}}
	r, _ := realStoreRig(t, fl)
	binding := accounting.Binding{Provider: "claude", AccountSlot: "acct-01", SessionID: "native-1"}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["spend_binding"] = binding })); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	if len(fl.specs) != 1 || fl.specs[0].SpendBinding == nil || *fl.specs[0].SpendBinding != binding {
		t.Fatalf("spec %+v", fl.specs)
	}
	fl2 := &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}}
	r2, _ := realStoreRig(t, fl2)
	if w := r2.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	if len(fl2.specs) != 1 || fl2.specs[0].SpendBinding != nil {
		t.Fatalf("unbound spec carries a binding: %+v", fl2.specs)
	}
	raw, _ := json.Marshal(fl2.specs[0])
	if strings.Contains(string(raw), "spend_binding") {
		t.Fatalf("wire form: %s", raw)
	}
}
