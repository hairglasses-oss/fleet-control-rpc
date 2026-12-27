package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// snapWithLabels is a decision snapshot for node-2 carrying real class labels.
func snapWithLabels() model.HostSnapshot {
	lab := func(axis, v string) model.Label { return model.Label{Axis: axis, Value: v, ObservedAt: t0} }
	return model.HostSnapshot{
		Host: model.Host{Hid: "node-2", RegistryName: "studio-host-2", Tag: "agent-host", State: "active"},
		Labels: map[string]model.Label{
			"cpu": lab("cpu", "std"), "mem": lab("mem", "l"), "gpu": lab("gpu", "none"),
			"host": lab("host", "alwayson"), "net": lab("net", "direct"), "st": lab("st", "local,home"),
		},
	}
}

func rigWithLabelledHost(t *testing.T, l model.Launcher) *rig {
	r := newRig(t, l)
	r.store.snaps = []model.HostSnapshot{snapWithLabels()}
	r.placer.dec = chosen("node-2")
	return r
}

func onlyLedgerRow(t *testing.T, r *rig) model.LedgerRow {
	t.Helper()
	if r.store.ledgerCalls != 1 || len(r.store.ledger) != 1 {
		t.Fatalf("ledger calls %d, rows %d, want exactly one of each", r.store.ledgerCalls, len(r.store.ledger))
	}
	return r.store.ledger[0]
}

func TestLedgerRowAfterDryRun(t *testing.T) {
	dry := &dryLauncher{
		fakeLauncher: fakeLauncher{res: agent.LaunchResult{State: "started"}},
		dryRes: agent.LaunchResult{
			Schema: agent.SchemaLaunch, Unit: "agent-x.scope", State: "failed", Reason: "no exec",
			Argv: []string{"systemd-run", "--scope", "--", "tmux"},
		},
	}
	r := rigWithLabelledHost(t, dry)
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["dry_run"] = true
		m["cmd"] = []string{"/opt/fleet-example/cmd", "--arg=MARKER-ARG"}
		m["env"] = map[string]string{"MARKER_KEY": "MARKER-VALUE"}
		m["cwd"] = "/home/MARKER-CWD"
	}))
	if w.Code != 200 {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	id := onlyID(t, r)
	row := onlyLedgerRow(t, r)
	if row.PlacementID != id || row.Kind != "agent" || row.Hid != "node-2" || row.Unit != "agent-"+id+".scope" {
		t.Errorf("identity: %+v", row)
	}
	if row.StartedAt != nil || row.CostUSD != nil || row.ExitCode != nil {
		t.Errorf("a dry run has no start, cost or exit code: %+v", row)
	}
	if row.EndedAt == nil || !row.EndedAt.Equal(t0) {
		t.Errorf("ended_at %v, want the release time %v", row.EndedAt, t0)
	}
	if row.HostRateUSDH == nil || *row.HostRateUSDH != 0.45 {
		t.Errorf("rate %v, want 0.45 from cpu=std mem=l", row.HostRateUSDH)
	}
	if row.CPUClass == nil || *row.CPUClass != "std" || row.NetClass == nil || *row.NetClass != "direct" ||
		strings.Join(row.StClasses, ",") != "local,home" {
		t.Errorf("classes: %+v", row)
	}
	if row.Requester == nil || *row.Requester != "studio-host/api-worker" || row.BudgetUSD == nil || *row.BudgetUSD != 10 || row.Preempted {
		t.Errorf("requester/budget/preempted: %+v", row)
	}
	b, _ := json.Marshal(row)
	if strings.Contains(string(b), "MARKER") {
		t.Errorf("request content reached the ledger: %s", b)
	}
}

func TestLedgerRowAfterFailedLaunch(t *testing.T) {
	l := &fakeLauncher{res: agent.LaunchResult{State: "failed", Reason: "systemd-run: exit 1", Unit: "agent-x.scope"}}
	r := rigWithLabelledHost(t, l)
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != 422 {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	row := onlyLedgerRow(t, r)
	if row.PlacementID != onlyID(t, r) || row.StartedAt != nil || row.CostUSD != nil || row.EndedAt == nil {
		t.Errorf("row %+v", row)
	}
}

func TestLedgerRowForOtherTerminalRunPaths(t *testing.T) {
	t.Run("no eligible host", func(t *testing.T) {
		r := rigWithLabelledHost(t, &fakeLauncher{})
		r.placer.dec = model.Decision{Reason: "no eligible host"}
		if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 409 {
			t.Fatalf("%d", w.Code)
		}
		row := onlyLedgerRow(t, r)
		if row.Hid != "" || row.CPUClass != nil || row.HostRateUSDH != nil {
			t.Errorf("a placement that never reached a host has no host columns: %+v", row)
		}
	})
	t.Run("no seat at acquire", func(t *testing.T) {
		r := rigWithLabelledHost(t, &fakeLauncher{})
		r.store.acquireErr = model.ErrNoSeat
		r.do("POST", "/v1/run", addrNode1, runReq(nil))
		row := onlyLedgerRow(t, r)
		if row.Hid != "node-2" || row.CPUClass == nil {
			t.Errorf("row %+v", row)
		}
	})
	t.Run("refused dry run", func(t *testing.T) {
		dry := &dryLauncher{dryRes: agent.LaunchResult{State: "refused", Reason: "cmd is empty"}}
		r := rigWithLabelledHost(t, dry)
		r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		onlyLedgerRow(t, r)
	})
	t.Run("dry run transport failure", func(t *testing.T) {
		dry := &dryLauncher{dryErr: errors.New("ssh: connection refused")}
		r := rigWithLabelledHost(t, dry)
		r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		onlyLedgerRow(t, r)
	})
}

// A placement that is still running, or whose outcome is unknown, is not
// terminal and gets no row.
func TestNoLedgerRowWhileNotTerminal(t *testing.T) {
	started := t0.Add(time.Second)
	t.Run("running", func(t *testing.T) {
		r := rigWithLabelledHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: started}})
		r.do("POST", "/v1/run", addrNode1, runReq(nil))
		if r.store.ledgerCalls != 0 {
			t.Errorf("ledger calls %d for a RUNNING placement", r.store.ledgerCalls)
		}
	})
	t.Run("start unknown", func(t *testing.T) {
		r := rigWithLabelledHost(t, &fakeLauncher{err: errors.New("ssh: timeout")})
		r.do("POST", "/v1/run", addrNode1, runReq(nil))
		if r.store.ledgerCalls != 0 {
			t.Errorf("ledger calls %d for a START_UNKNOWN placement", r.store.ledgerCalls)
		}
	})
	t.Run("release refused", func(t *testing.T) {
		r := rigWithLabelledHost(t, &fakeLauncher{res: agent.LaunchResult{State: "failed"}})
		r.store.releaseErr = errors.New("db locked")
		r.do("POST", "/v1/run", addrNode1, runReq(nil))
		if r.store.ledgerCalls != 0 {
			t.Errorf("ledger calls %d although the release failed", r.store.ledgerCalls)
		}
	})
}

// The ledger is observability: a failing insert is logged and the placement
// reply is unchanged.
func TestLedgerInsertFailureStillReplies(t *testing.T) {
	l := &fakeLauncher{res: agent.LaunchResult{State: "failed", Reason: "boom"}}
	r := rigWithLabelledHost(t, l)
	r.store.ledgerErr = errors.New("disk full")
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	body := decode(t, w)
	if w.Code != 422 || body["state"] != "FAILED" || body["reason"] != "boom" {
		t.Fatalf("reply changed by a ledger failure: %d %v", w.Code, body)
	}
	if len(r.evidence) != 1 {
		t.Errorf("evidence calls %d", len(r.evidence))
	}
	logged := false
	for _, l := range r.logs {
		logged = logged || (strings.Contains(l, "ledger") && strings.Contains(l, "disk full"))
	}
	if !logged {
		t.Errorf("failure not logged: %v", r.logs)
	}
}

func TestLedgerRowFromHeartbeatUnitAbsent(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	started := t0.Add(-2 * time.Hour)
	r.store.snaps = []model.HostSnapshot{snapWithLabels()}
	r.store.placements["P1"] = &model.Placement{
		PlacementID: "P1", Kind: "job", Hid: "node-2", Unit: "job-P1", State: model.PlRunning, StartedAt: &started,
		Request: model.Request{Kind: "job", Holder: "node-1/gate", BudgetUSD: 4},
	}
	r.store.renew = model.RenewResult{Absent: []model.Lease{{Hid: "node-2", PlacementID: "P1", Unit: "job-P1"}}}
	w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2"})
	if w.Code != 200 {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	row := onlyLedgerRow(t, r)
	if row.PlacementID != "P1" || row.Kind != "job" || row.Hid != "node-2" || row.StartedAt == nil {
		t.Fatalf("row %+v", row)
	}
	if row.CostUSD != nil {
		t.Errorf("cost %v, want unknown without model spend", row.CostUSD)
	}
	if row.BudgetUSD == nil || *row.BudgetUSD != 4 {
		t.Errorf("budget %v", row.BudgetUSD)
	}
}

// realStoreRig wires the api over a real sqlite store with one verified,
// active host that has two seats and real labels.
func realStoreRig(t *testing.T, l model.Launcher) (*rig, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fcp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.EnsureHost(ctx, model.RegistryHost{Hid: "node-2", RegistryName: "studio-host-2", SSHAlias: "node-2", Platform: "linux"}, t0); err != nil {
		t.Fatal(err)
	}
	ob := func(axis, v string) probe.Label { return probe.Label{Axis: axis, Value: v, State: probe.StateObserved} }
	rep := agent.HostReport{
		Schema: agent.SchemaHost, Hid: "node-2", Tag: model.TagAgentHost,
		Report: probe.Report{
			Schema: probe.Schema, Host: "node-2", ObservedAt: t0, Seats: probe.Seats{Count: 2},
			Labels: []probe.Label{ob("cpu", "std"), ob("mem", "l"), ob("gpu", "none"), ob("host", "alwayson"), ob("net", "direct"), ob("st", "local,home")},
		},
	}
	if err := st.ApplyHostReport(ctx, rep, t0); err != nil {
		t.Fatal(err)
	}
	v := t0
	if err := st.SetVerification(ctx, "node-2", &v, "digest-a", t0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetHostState(ctx, "node-2", model.HostActive, "verified", t0); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, l)
	r.srv.Store = st
	r.placer.dec = chosen("node-2")
	return r, st
}

func TestLedgerRowsInRealStore(t *testing.T) {
	ctx := context.Background()

	t.Run("dry run and failed launch each leave one row", func(t *testing.T) {
		dry := &dryLauncher{
			fakeLauncher: fakeLauncher{res: agent.LaunchResult{State: "failed", Reason: "systemd-run: exit 1"}},
			dryRes:       agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: "agent-x.scope", State: "failed", Argv: []string{"systemd-run", "--scope"}},
		}
		r, st := realStoreRig(t, dry)
		if w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true })); w.Code != 200 {
			t.Fatalf("dry run: %d %q", w.Code, w.Body.String())
		}
		r.srv.Rand = bytes.NewReader(bytes.Repeat([]byte{0x6b}, 4096)) // a second, distinct placement id
		if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 422 {
			t.Fatalf("failed launch: %d %q", w.Code, w.Body.String())
		}
		rows, err := st.Ledger(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("rows %d, want 2 (one per placement)", len(rows))
		}
		seen := map[string]bool{}
		for _, row := range rows {
			if seen[row.PlacementID] {
				t.Errorf("placement %s has two rows", row.PlacementID)
			}
			seen[row.PlacementID] = true
			if row.Hid != "node-2" || row.CPUClass == nil || *row.CPUClass != "std" || row.MemClass == nil || *row.MemClass != "l" {
				t.Errorf("classes not read from the store snapshot: %+v", row)
			}
			if row.HostRateUSDH == nil || *row.HostRateUSDH != 0.45 || row.CostUSD != nil || row.StartedAt != nil || row.EndedAt == nil {
				t.Errorf("rate/cost/times: %+v", row)
			}
			if strings.Join(row.StClasses, ",") != "local,home" || row.Requester == nil || *row.Requester != "studio-host/api-worker" {
				t.Errorf("st/requester: %+v", row)
			}
		}
	})

	t.Run("started then unit absent costs rate times hours", func(t *testing.T) {
		started := t0.Add(-2 * time.Hour)
		l := &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: started, Unit: "agent-x.scope"}}
		r, st := realStoreRig(t, l)
		if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 201 {
			t.Fatalf("run: %d %q", w.Code, w.Body.String())
		}
		if rows, _ := st.Ledger(ctx, 10); len(rows) != 0 {
			t.Fatalf("a RUNNING placement already has %d row(s)", len(rows))
		}
		w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", NProc: 8})
		if w.Code != 200 {
			t.Fatalf("heartbeat: %d %q", w.Code, w.Body.String())
		}
		rows, err := st.Ledger(ctx, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows %v err %v", rows, err)
		}
		row := rows[0]
		if row.StartedAt == nil || !row.StartedAt.Equal(started) || row.EndedAt == nil || !row.EndedAt.Equal(t0) {
			t.Errorf("times: %+v", row)
		}
		if row.CostUSD != nil {
			t.Errorf("cost %v, want unknown without model spend", row.CostUSD)
		}
		// A second heartbeat finds the placement terminal and adds no row.
		r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", NProc: 8})
		if rows, _ := st.Ledger(ctx, 10); len(rows) != 1 {
			t.Errorf("rows after a second heartbeat: %d", len(rows))
		}
	})
}
