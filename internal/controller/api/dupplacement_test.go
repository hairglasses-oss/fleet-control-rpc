package api

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestDuplicatePlacementDetection: one placement id listed as a live unit by
// two hosts' fresh heartbeats reads as a duplicate on GET /v1/fleet, in
// /metrics and in the log; inactive, foreign and id-less units never count; a
// sighting older than the lease TTL stops counting; a host's newer heartbeat
// without the unit clears it; and the detected counter keeps the distinct id.
func TestDuplicatePlacementDetection(t *testing.T) {
	r := readFixture(t)
	r.store.hosts["node-1"] = model.Host{Hid: "node-1", RegistryName: "studio-host", Tag: model.TagAgentHost, State: model.HostActive}
	r.srv.Store = &gaugeStore{fakeStore: r.store} // accounting metrics for /metrics
	r.store.renew = model.RenewResult{Outcomes: []model.RenewOutcome{}}
	clock := t0
	r.srv.Now = func() time.Time { return clock }
	beat := func(hid, addr string, units ...agent.UnitState) {
		t.Helper()
		r.store.renew.Hid = hid
		hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: hid, At: clock, Units: units}
		if w := r.do("POST", "/v1/hosts/"+hid+"/heartbeat", addr, hb); w.Code != 200 {
			t.Fatalf("heartbeat %s: %d %s", hid, w.Code, w.Body.String())
		}
	}
	live := func(pid string) agent.UnitState {
		return agent.UnitState{Unit: "agent-" + pid + ".scope", PlacementID: pid, Active: true}
	}
	dups := func() ([]any, float64, string) {
		t.Helper()
		doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
		list, _ := doc["duplicate_placements"].([]any)
		n, _ := doc["counts"].(map[string]any)["duplicate_placements"].(float64)
		return list, n, r.do("GET", "/metrics", addrMobile, nil).Body.String()
	}

	// node-2 runs p1 plus units that must never count; node-1 runs p2 (no overlap).
	beat("node-2", addrNode2, live("p1"),
		agent.UnitState{Unit: "agent-p9.scope", PlacementID: "p9", Active: false},
		agent.UnitState{Unit: "agent-nosession.scope", PlacementID: "p8", Active: true, Foreign: true},
		agent.UnitState{Unit: "job-x.scope", Active: true})
	beat("node-1", addrNode1, live("p2"), agent.UnitState{Unit: "agent-p9.scope", PlacementID: "p9", Active: false},
		agent.UnitState{Unit: "agent-nosession.scope", PlacementID: "p8", Active: true, Foreign: true})
	if list, n, _ := dups(); len(list) != 0 || n != 0 {
		t.Fatalf("no overlap yet: %v n=%v", list, n)
	}
	if len(r.logs) != 0 {
		t.Fatalf("logs without a duplicate: %v", r.logs)
	}

	// 30 s later node-1 also reports p1: duplicate, logged by the second reporter.
	clock = t0.Add(30 * time.Second)
	beat("node-1", addrNode1, live("p2"), live("p1"))
	list, n, metrics := dups()
	want := []any{map[string]any{
		"placement_id": "p1", "first_seen": "2026-11-08T01:30:30Z",
		"hosts": []any{
			map[string]any{"hid": "node-1", "unit": "agent-p1.scope", "seen_at": "2026-11-08T01:30:30Z"},
			map[string]any{"hid": "node-2", "unit": "agent-p1.scope", "seen_at": "2026-11-08T01:30:00Z"},
		},
	}}
	if !reflect.DeepEqual(list, want) || n != 1 {
		t.Fatalf("duplicates\n got %v n=%v\nwant %v", list, n, want)
	}
	if !strings.Contains(metrics, "fleet_duplicate_placements 1\n") || !strings.Contains(metrics, "fleet_duplicate_placements_detected_total 1\n") {
		t.Errorf("metrics lack duplicate lines")
	}
	if len(r.logs) != 1 || r.logs[0] != "heartbeat node-1: duplicate placement p1 also live on [node-2]" {
		t.Errorf("logs %v", r.logs)
	}

	// Past the lease TTL from node-2's only heartbeat its sighting is stale.
	// node-1 beats again with p1 then: no new log line, nothing listed.
	clock = t0.Add(model.LeaseTTL + time.Second)
	beat("node-1", addrNode1, live("p2"), live("p1"))
	if list, n, metrics := dups(); len(list) != 0 || n != 0 || !strings.Contains(metrics, "fleet_duplicate_placements 0\n") {
		t.Fatalf("stale sighting still counted: %v n=%v", list, n)
	}
	if len(r.logs) != 1 {
		t.Errorf("a stale sighting was logged as a duplicate: %v", r.logs)
	}

	// node-2 returns still running p1: duplicate again, same first_seen; then node-1
	// drops p1 and the duplicate clears, while the detected counter stays 1.
	clock = t0.Add(100 * time.Second)
	beat("node-2", addrNode2, live("p1"))
	if list, _, _ := dups(); len(list) != 1 || list[0].(map[string]any)["first_seen"] != "2026-11-08T01:30:30Z" {
		t.Fatalf("returned duplicate: %v", list)
	}
	beat("node-1", addrNode1, live("p2"))
	if list, n, metrics := dups(); len(list) != 0 || n != 0 || !strings.Contains(metrics, "fleet_duplicate_placements_detected_total 1\n") {
		t.Fatalf("cleared duplicate: %v n=%v", list, n)
	}
}
