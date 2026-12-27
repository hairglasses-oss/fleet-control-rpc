package api

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestHeartbeatReconcileCounters: every heartbeat's outcomes, including the
// handler's absent/released verdicts and an unknown verdict (read as other),
// add to the host's reconcile counts on GET /v1/fleet; last describes only the
// newest heartbeat; a host this process never heard from reads null; and
// /metrics sums the verdicts with no host label.
func TestHeartbeatReconcileCounters(t *testing.T) {
	r := readFixture(t)
	node2 := adviseHost("node-2", 1, 8, apf(1), 5*time.Second)
	r.store.snaps = append(r.store.snaps, node2)
	r.store.placements["prun"] = &model.Placement{PlacementID: "prun", State: model.PlRunning}
	r.store.placements["pres"] = &model.Placement{PlacementID: "pres", State: model.PlReserved}

	r.store.renew = model.RenewResult{
		Hid: "node-2", At: t0,
		Outcomes: []model.RenewOutcome{
			{Unit: "agent-a", PlacementID: "pa", Verdict: "renewed"},
			{Unit: "agent-b", PlacementID: "pb", Verdict: "renewed"},
			{Unit: "agent-c", Verdict: "orphan"},
			{Unit: "agent-d", PlacementID: "pd", Verdict: "denied"},
			{Unit: "agent-e", Verdict: "weird-new-verdict"},
		},
		Absent: []model.Lease{
			{Hid: "node-2", PlacementID: "prun", Unit: "agent-prun"},
			{Hid: "node-2", PlacementID: "pres", Unit: "agent-pres"},
		},
	}
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0, Units: []agent.UnitState{{Unit: "agent-a", Active: true}}}
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		t.Fatalf("heartbeat 1: code %d %q", w.Code, w.Body.String())
	}
	// Second heartbeat: one renewal only, a minute later.
	r.srv.Now = func() time.Time { return t0.Add(time.Minute) }
	r.store.renew = model.RenewResult{Hid: "node-2", At: t0.Add(time.Minute), Outcomes: []model.RenewOutcome{{Unit: "agent-a", PlacementID: "pa", Verdict: "renewed"}}}
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		t.Fatalf("heartbeat 2: code %d %q", w.Code, w.Body.String())
	}

	doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
	byHid := map[string]map[string]any{}
	for _, h := range doc["hosts"].([]any) {
		m := h.(map[string]any)
		byHid[m["hid"].(string)] = m
	}
	if byHid["node-1"]["reconcile"] != nil {
		t.Errorf("node-1 never heartbeated this process: reconcile %v, want null", byHid["node-1"]["reconcile"])
	}
	rec, ok := byHid["node-2"]["reconcile"].(map[string]any)
	if !ok {
		t.Fatalf("node-2 reconcile %v", byHid["node-2"]["reconcile"])
	}
	wantCounts := map[string]any{"renewed": 3.0, "denied": 1.0, "orphan": 1.0, "foreign": 0.0, "ignored": 0.0, "absent": 1.0, "released": 1.0, "other": 1.0}
	if !reflect.DeepEqual(rec["counts"], wantCounts) {
		t.Errorf("counts %v, want %v", rec["counts"], wantCounts)
	}
	if want := map[string]any{"renewed": 1.0}; !reflect.DeepEqual(rec["last"], want) {
		t.Errorf("last %v, want %v", rec["last"], want)
	}
	if rec["since"] != "2026-11-08T01:30:00Z" || rec["last_at"] != "2026-11-08T01:31:00Z" {
		t.Errorf("since %v last_at %v", rec["since"], rec["last_at"])
	}
	if n, _ := doc["note"].(string); !strings.Contains(n, "reconcile counts") {
		t.Errorf("note does not explain reconcile: %q", n)
	}

	// fakeStore has no accounting metrics; gaugeStore supplies them.
	r.srv.Store = &gaugeStore{fakeStore: r.store}
	w := r.do("GET", "/metrics", addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("metrics code %d", w.Code)
	}
	body := w.Body.String()
	for _, line := range []string{
		`fleet_heartbeat_outcomes_total{verdict="renewed"} 3`,
		`fleet_heartbeat_outcomes_total{verdict="released"} 1`,
		`fleet_heartbeat_outcomes_total{verdict="other"} 1`,
		`fleet_heartbeat_outcomes_total{verdict="foreign"} 0`,
	} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("metrics missing %q", line)
		}
	}
	if strings.Contains(body, `fleet_heartbeat_outcomes_total{hid=`) || strings.Contains(body, `weird-new-verdict`) {
		t.Error("metrics leak host or verdict text into labels")
	}
}
