package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// readFixture is the small fleet the three read routes are tested on:
//
//	node-1  heartbeat 5s old  (FRESH)  fresh session list, two sessions
//	node-3  heartbeat 200s old (STALE) stale session list, one session
//	node-8  never heartbeat   (NEVER)  stale, empty session list
//
// node-1 has one RUNNING agent placement, node-3 one LAUNCHING job; one QUEUED job has
// no host yet and one EXITED job must not count.
func readFixture(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, &fakeLauncher{})
	node1 := adviseHost("node-1", 1, 8, apf(2), 5*time.Second)
	node1.Host.SSHAlias, node1.Host.MagicDNS, node1.Host.TailnetIP = "node-1-ssh", "studio-host.example.invalid", "198.51.100.1"
	node1.SeatsTotal, node1.SeatsFree = 4, 3
	node1.Leases = []model.Lease{{Hid: "node-1", SlotIndex: 0}}
	node1.Labels = map[string]model.Label{"mem": {Axis: "mem", Value: "xl", ObservedAt: t0}}
	node3 := adviseHost("node-3", 1, 8, apf(2), 200*time.Second)
	node3.Host.MagicDNS = "node-3.example.invalid"
	node8 := adviseHost("node-8", 0.2, 8, apf(0.1), 5*time.Second)
	node8.Host.LastHeartbeat = nil
	r.store.snaps = []model.HostSnapshot{node8, node3, node1} // unsorted on purpose
	r.srv.Aliases = AliasIndex{"node-1": {"old-node-1"}}

	seen := t0.Add(-10 * time.Second)
	r.store.sessions = map[string][]model.Session{
		"node-1": {
			{SessionID: "s-b", Name: "worker", Tool: "codex", Inbox: "none", SeenAt: seen},
			{SessionID: "s-a", Name: "api-worker", Tool: "claude", Cwd: "/data/work", Tmux: "agent-x@agent-x:0.0", Inbox: "uds", SeenAt: seen.Add(2 * time.Second)},
		},
		"node-3": {{SessionID: "s-c", Name: "old", Tool: "claude", Tmux: "main:1.0", Inbox: "tmux", SeenAt: t0.Add(-5 * time.Minute)}},
	}
	r.store.stale = map[string]bool{"node-3": true, "node-8": true}

	ids := []string{"p1", "p2", "p3", "p4"}
	pls := []model.Placement{
		{PlacementID: "p1", Kind: "agent", Hid: "node-1", State: model.PlRunning},
		{PlacementID: "p2", Kind: "job", Hid: "node-3", State: model.PlLaunching},
		{PlacementID: "p3", Kind: "job", State: model.PlQueued},
		{PlacementID: "p4", Kind: "job", Hid: "node-1", State: model.PlExited},
	}
	for i := range pls {
		r.store.placements[ids[i]] = &pls[i]
	}
	r.store.order = ids
	return r
}

func getDoc(t *testing.T, r *rig, path, remote string, wantCode int) map[string]any {
	t.Helper()
	w := r.do("GET", path, remote, nil)
	if w.Code != wantCode {
		t.Fatalf("GET %s: code %d, want %d: %s", path, w.Code, wantCode, w.Body.String())
	}
	return decode(t, w)
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestFleetShape(t *testing.T) {
	r := readFixture(t)
	doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
	if doc["schema"] != "fleet.snapshot.v1" || doc["generated_at"] != "2026-11-08T01:30:00Z" {
		t.Fatalf("schema/generated_at: %v %v", doc["schema"], doc["generated_at"])
	}
	wantTop := []string{"advise_pick", "counts", "duplicate_placements", "generated_at", "hosts", "lost_after_s", "note", "partition_brake", "placements_truncated", "schema", "store_backup"}
	if got := keysOf(doc); !reflect.DeepEqual(got, wantTop) {
		t.Errorf("top-level keys %v, want %v", got, wantTop)
	}
	counts := doc["counts"].(map[string]any)
	wantCounts := map[string]any{"hosts": 3.0, "fresh": 1.0, "stale": 1.0, "never": 1.0, "sessions": 2.0, "sessions_stale": 1.0, "placements_active": 3.0, "placements_queued": 0.0, "placements_stopping": 0.0, "unknown": 1.0, "lost": 0.0, "duplicate_placements": 0.0, "tools_complete": 0.0}
	if !reflect.DeepEqual(counts, wantCounts) {
		t.Errorf("counts %v, want %v", counts, wantCounts)
	}
	if doc["advise_pick"] != "node-1" {
		t.Errorf("advise_pick %v, want node-1", doc["advise_pick"])
	}
	if doc["placements_truncated"] != false {
		t.Errorf("placements_truncated %v", doc["placements_truncated"])
	}
	if n, _ := doc["note"].(string); n == "" {
		t.Error("note is empty")
	}
	hosts := doc["hosts"].([]any)
	if len(hosts) != 3 {
		t.Fatalf("%d hosts", len(hosts))
	}
	wantHostKeys := []string{"codexwall", "deploy", "excluded", "freshness", "generation", "gitsync", "heartbeat_at", "hid", "hotproc", "labels", "liveness", "load", "placements", "placements_at_risk", "providers", "reconcile", "registry_name", "seats", "sessions", "state", "tag", "tools", "verified"}
	byHid := map[string]map[string]any{}
	var order []string
	for _, h := range hosts {
		m := h.(map[string]any)
		hid := m["hid"].(string)
		order = append(order, hid)
		byHid[hid] = m
		if got := keysOf(m); !reflect.DeepEqual(got, wantHostKeys) {
			t.Errorf("%s keys %v, want %v", hid, got, wantHostKeys)
		}
	}
	if !reflect.DeepEqual(order, []string{"node-1", "node-3", "node-8"}) {
		t.Errorf("host order %v", order)
	}
	node1 := byHid["node-1"]
	if node1["freshness"] != "FRESH" || node1["tag"] != "tag:agent-host" || node1["registry_name"] != "r-node-1" || node1["state"] != model.HostUnverified || node1["verified"] != false {
		t.Errorf("node-1 scalars: %v", node1)
	}
	if !reflect.DeepEqual(node1["seats"], map[string]any{"total": 4.0, "leased": 1.0, "free": 3.0}) {
		t.Errorf("node-1 seats %v", node1["seats"])
	}
	if !reflect.DeepEqual(node1["labels"], map[string]any{"mem": "xl"}) {
		t.Errorf("node-1 labels %v", node1["labels"])
	}
	if !reflect.DeepEqual(node1["sessions"], map[string]any{"count": 2.0, "stale": false}) {
		t.Errorf("node-1 sessions %v", node1["sessions"])
	}
	if !reflect.DeepEqual(node1["placements"], map[string]any{"agent": 1.0}) {
		t.Errorf("node-1 placements %v", node1["placements"])
	}
	load := node1["load"].(map[string]any)
	if load["fresh"] != true || load["live_sessions"] != 2.0 || load["per_cpu"] != 0.125 {
		t.Errorf("node-1 load %v", load)
	}
	if d := node1["deploy"].(map[string]any); d["state"] != "unknown" || d["reason"] != "never_reported" {
		t.Errorf("node-1 deploy %v", d)
	}
	if node1["excluded"] != false {
		t.Errorf("node-1 excluded %v", node1["excluded"])
	}
}

// TestFleetStaleAndNever: a STALE or NEVER host is shown, labelled, and its
// unknowns are null, never zero.
func TestFleetStaleAndNever(t *testing.T) {
	r := readFixture(t)
	doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
	byHid := map[string]map[string]any{}
	for _, h := range doc["hosts"].([]any) {
		m := h.(map[string]any)
		byHid[m["hid"].(string)] = m
	}
	node3, node8 := byHid["node-3"], byHid["node-8"]
	if node3["freshness"] != "STALE" || node3["heartbeat_at"] == nil {
		t.Errorf("node-3: freshness %v heartbeat_at %v", node3["freshness"], node3["heartbeat_at"])
	}
	if l := node3["load"].(map[string]any); l["fresh"] != false || l["live_sessions"] != nil {
		t.Errorf("node-3 load %v: want fresh false, live_sessions null", l)
	}
	// stale list with a row: the last report's count, flagged stale
	if !reflect.DeepEqual(node3["sessions"], map[string]any{"count": 1.0, "stale": true}) {
		t.Errorf("node-3 sessions %v", node3["sessions"])
	}
	if !reflect.DeepEqual(node3["placements"], map[string]any{"job": 1.0}) {
		t.Errorf("node-3 placements %v", node3["placements"])
	}
	if node8["freshness"] != "NEVER" || node8["heartbeat_at"] != nil || node8["load"] != nil {
		t.Errorf("node-8: %v", node8)
	}
	// stale and empty: unknown, not zero
	if !reflect.DeepEqual(node8["sessions"], map[string]any{"count": nil, "stale": true}) {
		t.Errorf("node-8 sessions %v, want count null", node8["sessions"])
	}
	if !reflect.DeepEqual(node8["placements"], map[string]any{}) {
		t.Errorf("node-8 placements %v", node8["placements"])
	}
}

// TestFleetFreshnessBoundary: exactly the lease TTL is still FRESH; one second
// more is STALE.
func TestFleetFreshnessBoundary(t *testing.T) {
	cases := []struct {
		age  time.Duration
		want string
	}{
		{model.LeaseTTL, "FRESH"},
		{model.LeaseTTL + time.Second, "STALE"},
	}
	for _, c := range cases {
		r := newRig(t, &fakeLauncher{})
		r.store.snaps = []model.HostSnapshot{adviseHost("node-1", 1, 8, apf(2), c.age)}
		doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
		if got := doc["hosts"].([]any)[0].(map[string]any)["freshness"]; got != c.want {
			t.Errorf("age %v: freshness %v, want %s", c.age, got, c.want)
		}
	}
}

// TestFleetPickMatchesAdvise: advise_pick is the pick /v1/advise returns with
// default limits, on the fleet advise_test uses.
func TestFleetPickMatchesAdvise(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = adviseFleet()
	want := getAdvise(t, r, "")
	if want.Pick == nil {
		t.Fatal("fixture has no advise pick")
	}
	doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
	if doc["advise_pick"] != *want.Pick {
		t.Errorf("advise_pick %v, /v1/advise pick %s", doc["advise_pick"], *want.Pick)
	}
	// no eligible host: null, not an empty string
	r2 := newRig(t, &fakeLauncher{})
	never := adviseHost("node-8", 0.2, 8, apf(0.1), 5*time.Second)
	never.Host.LastHeartbeat = nil
	r2.store.snaps = []model.HostSnapshot{never}
	if doc := getDoc(t, r2, "/v1/fleet", addrMobile, 200); doc["advise_pick"] != nil {
		t.Errorf("advise_pick %v, want null", doc["advise_pick"])
	}
}

func TestFleetActivePlacementsOnly(t *testing.T) {
	r := readFixture(t)
	getDoc(t, r, "/v1/fleet", addrMobile, 200)
	if len(r.store.placementStates) != 1 {
		t.Fatalf("placement reads: %v", r.store.placementStates)
	}
	got := append([]string(nil), r.store.placementStates[0]...)
	sort.Strings(got)
	want := []string{model.PlLaunching, model.PlQueued, model.PlReserved, model.PlRunning, model.PlStartUnknown}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("states read %v, want %v", got, want)
	}
	if r.store.placementLimits[0] != maxFleetPlacements {
		t.Errorf("limit %d", r.store.placementLimits[0])
	}
}

func TestFleetBadParameter(t *testing.T) {
	r := readFixture(t)
	for _, q := range []string{"?x=1", "?hid=node-1"} {
		doc := getDoc(t, r, "/v1/fleet"+q, addrMobile, http.StatusBadRequest)
		if doc["error"] == nil {
			t.Errorf("%s: no error body: %v", q, doc)
		}
	}
}

// TestFleetIsReadOnly: the three read routes change nothing in the store.
func TestReadRoutesAreReadOnly(t *testing.T) {
	for _, path := range []string{"/v1/fleet", "/v1/sessions", "/v1/resolve?name=node-1"} {
		r := readFixture(t)
		beforeSnaps, _ := json.Marshal(r.store.snaps)
		beforeSess, _ := json.Marshal(r.store.sessions)
		beforePl, _ := json.Marshal(r.store.placements)
		beforeCalls := r.store.calls()
		beforeHist := r.srv.adv.history("node-1", t0)
		if w := r.do("GET", path, addrMobile, nil); w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		afterSnaps, _ := json.Marshal(r.store.snaps)
		afterSess, _ := json.Marshal(r.store.sessions)
		afterPl, _ := json.Marshal(r.store.placements)
		if string(beforeSnaps) != string(afterSnaps) || string(beforeSess) != string(afterSess) || string(beforePl) != string(afterPl) {
			t.Errorf("%s changed store data", path)
		}
		if !reflect.DeepEqual(beforeCalls, r.store.calls()) {
			t.Errorf("%s made mutating calls: %v -> %v", path, beforeCalls, r.store.calls())
		}
		if !reflect.DeepEqual(beforeHist, r.srv.adv.history("node-1", t0)) {
			t.Errorf("%s changed the advise load history", path)
		}
		if len(r.store.hostStates)+len(r.store.drains)+len(r.store.applied)+len(r.store.replaced) != 0 {
			t.Errorf("%s wrote host state", path)
		}
	}
}

// TestReadRoutesAuthzParity: the new routes take the same callers as
// /v1/hosts (a mobile node reads; an unknown node and an untagged node are
// refused with the same status and text) and only GET.
func TestReadRoutesAuthzParity(t *testing.T) {
	paths := []string{"/v1/sessions", "/v1/resolve?name=node-1", "/v1/fleet"}
	for _, p := range paths {
		r := authzRig(t)
		ref := r.do("GET", "/v1/hosts", addrNobody, nil)
		w := r.do("GET", p, addrNobody, nil)
		if w.Code != ref.Code || w.Body.String() != ref.Body.String() || w.Code != http.StatusForbidden {
			t.Errorf("%s unknown node: %d %q, /v1/hosts gives %d %q", p, w.Code, w.Body.String(), ref.Code, ref.Body.String())
		}
		ref = r.do("GET", "/v1/hosts", addrUntagged, nil)
		w = r.do("GET", p, addrUntagged, nil)
		if w.Code != ref.Code || w.Body.String() != ref.Body.String() {
			t.Errorf("%s untagged: %d %q, /v1/hosts gives %d %q", p, w.Code, w.Body.String(), ref.Code, ref.Body.String())
		}
		if w := r.do("GET", p, addrMobile, nil); w.Code != 200 {
			t.Errorf("%s as mobile: %d %q", p, w.Code, w.Body.String())
		}
		if w := r.do("GET", p, addrNode1, nil); w.Code != 200 {
			t.Errorf("%s as agent-host: %d %q", p, w.Code, w.Body.String())
		}
		for _, m := range []string{"POST", "PUT", "DELETE"} {
			if w := r.do(m, p, addrNode1, "{}"); w.Code != http.StatusMethodNotAllowed && w.Code != http.StatusNotFound {
				t.Errorf("%s %s: code %d, want 405", m, p, w.Code)
			}
		}
		if len(r.store.calls()) != 0 {
			t.Errorf("%s: store was written: %v", p, r.store.calls())
		}
	}
}

// TestFleetLivenessAndAtRisk: a silent host reads UNKNOWN, then
// LOST, and lists the work that may still run on it; a fresh host lists none;
// the brake engages only when a majority of heartbeating agent hosts is silent.
func TestFleetLivenessAndAtRisk(t *testing.T) {
	r := readFixture(t)
	host := func(doc map[string]any, hid string) map[string]any {
		for _, h := range doc["hosts"].([]any) {
			if m := h.(map[string]any); m["hid"] == hid {
				return m
			}
		}
		t.Fatalf("no host %s", hid)
		return nil
	}
	doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
	node1, node3, node8 := host(doc, "node-1"), host(doc, "node-3"), host(doc, "node-8")
	if node1["liveness"] != "FRESH" || len(node1["placements_at_risk"].(map[string]any)) != 0 {
		t.Errorf("node-1 fresh with a running placement lists nothing at risk: %v %v", node1["liveness"], node1["placements_at_risk"])
	}
	if risk := node3["placements_at_risk"].(map[string]any); node3["liveness"] != "UNKNOWN" || risk["LAUNCHING"] != 1.0 || len(risk) != 1 {
		t.Errorf("node-3 silent 200 s: liveness %v at risk %v, want UNKNOWN {LAUNCHING:1}", node3["liveness"], risk)
	}
	if node8["liveness"] != "NEVER" {
		t.Errorf("node-8: %v", node8["liveness"])
	}
	if doc["lost_after_s"] != 600.0 {
		t.Errorf("lost_after_s %v", doc["lost_after_s"])
	}
	b := doc["partition_brake"].(map[string]any)
	if b["engaged"] != false || b["considered"] != 2.0 || b["silent"] != 1.0 {
		t.Errorf("1 of 2 silent does not engage the brake: %v", b)
	}

	lost := t0.Add(-model.HostLostAfter - time.Minute)
	for i := range r.store.snaps {
		if r.store.snaps[i].Host.Hid == "node-3" || r.store.snaps[i].Host.Hid == "node-1" {
			r.store.snaps[i].Host.LastHeartbeat = &lost
		}
	}
	doc = getDoc(t, r, "/v1/fleet", addrMobile, 200)
	node1, node3 = host(doc, "node-1"), host(doc, "node-3")
	if node3["liveness"] != "LOST" || node3["placements_at_risk"].(map[string]any)["LAUNCHING"] != 1.0 {
		t.Errorf("node-3 silent past lost_after: %v %v", node3["liveness"], node3["placements_at_risk"])
	}
	if node1["placements_at_risk"].(map[string]any)["RUNNING"] != 1.0 {
		t.Errorf("node-1 lost with a running placement: %v", node1["placements_at_risk"])
	}
	c := doc["counts"].(map[string]any)
	if c["lost"] != 2.0 || c["unknown"] != 0.0 {
		t.Errorf("counts lost/unknown: %v", c)
	}
	if b := doc["partition_brake"].(map[string]any); b["engaged"] != true || b["reason"] != "majority_silent" {
		t.Errorf("2 of 2 silent engages the brake: %v", b)
	}
}
