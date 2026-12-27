package store

import (
	"context"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestRecordUsageTerminalIdentityAndNulls(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	mustAcquire(t, s, "node-1", "build-7", t0)
	forceState(t, s, "build-7", model.PlRunning)
	row := model.LedgerRow{PlacementID: "build-7", Kind: "job", Hid: "node-1", Unit: "job-build-7.scope"}
	if err := s.InsertLedger(ctx, row); err != nil {
		t.Fatal(err)
	}
	cpu := 2.5
	rss := int64(4096)
	io := int64(46)
	u := agent.FinalUsage{PlacementID: "build-7", Unit: "job-build-7.scope", Slice: "agent-job_build_7.slice", CPUSeconds: &cpu, PeakRSSBytes: &rss, IOBytes: &io}
	read := func() model.LedgerRow {
		t.Helper()
		rows, err := s.Ledger(ctx, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows %+v %v", rows, err)
		}
		return rows[0]
	}
	if err := s.RecordUsage(ctx, "node-1", []agent.FinalUsage{u}); err != nil {
		t.Fatal(err)
	}
	if read().CPUSeconds != nil {
		t.Fatal("settled a running operation from accounting")
	}
	forceState(t, s, "build-7", model.PlExited)
	if err := s.RecordUsage(ctx, "node-2", []agent.FinalUsage{u}); err != nil {
		t.Fatal(err)
	}
	if read().CPUSeconds != nil {
		t.Fatal("wrong host populated usage")
	}
	if err := s.RecordUsage(ctx, "node-1", []agent.FinalUsage{u}); err != nil {
		t.Fatal(err)
	}
	r := read()
	if r.CPUSeconds == nil || *r.CPUSeconds != cpu || r.PeakRSSBytes == nil || *r.PeakRSSBytes != rss || r.IOBytes == nil || *r.IOBytes != io || r.ModelSpendUSD != nil {
		t.Fatalf("row %+v", r)
	}
	cpu = 999
	if err := s.RecordUsage(ctx, "node-1", []agent.FinalUsage{u}); err != nil {
		t.Fatal(err)
	}
	if *read().CPUSeconds != 2.5 {
		t.Fatal("duplicate overwrote final measurement")
	}
	u.Slice = "agent.slice"
	if s.RecordUsage(ctx, "node-1", []agent.FinalUsage{u}) == nil {
		t.Fatal("accepted foreign slice")
	}
}
