package api

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Exercise the actual agent unit-name contract against SQLite, rather than
// faking Renew: the launch scope always includes its .scope suffix.
func TestHeartbeatKeepsLiveScopeAndSettlesAfterLeaseExpiry(t *testing.T) {
	ctx := context.Background()
	r, st := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != 201 {
		t.Fatalf("run: %d %s", w.Code, w.Body.String())
	}
	ps, err := st.Placements(ctx, nil, 10)
	if err != nil || len(ps) != 1 {
		t.Fatalf("placements: %v %v", ps, err)
	}
	p := ps[0]
	u := agent.UnitState{Unit: agent.LaunchSpec{Kind: p.Kind, PlacementID: p.PlacementID}.Unit(), Kind: p.Kind, PlacementID: p.PlacementID, Active: true}
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", Units: []agent.UnitState{u}, NProc: 8}
	beat := func() {
		t.Helper()
		if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
			t.Fatalf("heartbeat: %d %s", w.Code, w.Body.String())
		}
	}
	assertRunning := func() {
		t.Helper()
		got, err := st.Placement(ctx, p.PlacementID)
		if err != nil || got.State != model.PlRunning {
			t.Fatalf("live scope must remain RUNNING: %+v %v", got, err)
		}
		rows, err := st.Ledger(ctx, 10)
		if err != nil || len(rows) != 0 {
			t.Fatalf("live scope must have no terminal ledger: %+v %v", rows, err)
		}
	}
	beat()
	assertRunning()
	now := t0.Add(model.LeaseTTL + time.Second)
	expired, err := st.Expire(ctx, now)
	if err != nil || len(expired) != 1 {
		t.Fatalf("expire: %+v %v", expired, err)
	}
	r.srv.Now = func() time.Time { return now }
	assertRunning() // Expiry alone is never completion evidence.

	// Reuse the freed seat. Completing the old placement must not release
	// or renew this new lease, despite its identical host and slot.
	if err := st.CreatePlacement(ctx, model.Placement{PlacementID: "replacement", Kind: "job", State: model.PlQueued, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	newLease, err := st.Acquire(ctx, "node-2", "replacement", "other", "job-replacement.scope", now)
	if err != nil {
		t.Fatal(err)
	}
	beat()
	assertRunning()
	hb.Units = nil // A successful authoritative unit inventory now observes exit.
	cpu := 3.25
	rss := int64(4096)
	io := int64(8192)
	spec := agent.LaunchSpec{Kind: p.Kind, PlacementID: p.PlacementID}
	hb.Usage = []agent.FinalUsage{{PlacementID: p.PlacementID, Unit: spec.Unit(), Slice: spec.PlacementSlice(), CPUSeconds: &cpu, PeakRSSBytes: &rss, IOBytes: &io}}
	beat()
	got, err := st.Placement(ctx, p.PlacementID)
	if err != nil || got.State != model.PlExited {
		t.Fatalf("exited orphan: %+v %v", got, err)
	}
	beat() // Idempotent: no duplicate row or changed end time.
	rows, err := st.Ledger(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].PlacementID != p.PlacementID || rows[0].ExitCode != nil {
		t.Fatalf("ledger: %+v %v", rows, err)
	}
	if rows[0].CPUSeconds == nil || *rows[0].CPUSeconds != cpu || rows[0].PeakRSSBytes == nil || *rows[0].PeakRSSBytes != rss || rows[0].IOBytes == nil || *rows[0].IOBytes != io {
		t.Fatalf("terminal usage did not reach ledger: %+v", rows[0])
	}
	sn, err := st.Snapshot(ctx, "node-2")
	if err != nil || len(sn.Leases) != 1 || sn.Leases[0].PlacementID != newLease.PlacementID || sn.Leases[0].Epoch != newLease.Epoch {
		t.Fatalf("replacement lease changed: %+v %v", sn.Leases, err)
	}
}
