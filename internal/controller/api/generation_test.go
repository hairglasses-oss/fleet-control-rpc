package api

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const (
	bootA = "00000000-0000-4000-9000-000000009015"
	bootB = "7c9d0e1f-2a3b-4c5d-8e6f-0123456789ab"
)

// TestGenerationTrackerKinds: the first generation is a baseline; the same
// generation again is no change; a new agent start on the same boot is an
// agent_restart; a new boot id is a reboot (even with a new start); a
// heartbeat without a generation, or with a zero start, changes nothing; a
// malformed boot id reads as unknown, so it cannot fake a reboot; a boot id
// first read later by the same process fills in without a change.
func TestGenerationTrackerKinds(t *testing.T) {
	var g generationTracker
	s1 := t0
	s2 := t0.Add(time.Hour)
	s3 := t0.Add(2 * time.Hour)
	steps := []struct {
		name string
		gen  *agent.Generation
		want string
	}{
		{"baseline", &agent.Generation{BootID: bootA, AgentStart: s1}, ""},
		{"same", &agent.Generation{BootID: bootA, AgentStart: s1}, ""},
		{"no generation", nil, ""},
		{"zero start", &agent.Generation{BootID: bootB}, ""},
		{"agent restart", &agent.Generation{BootID: bootA, AgentStart: s2}, GenAgentRestart},
		{"malformed boot id is unknown, not a reboot", &agent.Generation{BootID: "NOT A BOOT ID", AgentStart: s2}, ""},
		{"reboot", &agent.Generation{BootID: bootB, AgentStart: s3}, GenReboot},
	}
	for i, st := range steps {
		if got := g.record("node-2", st.gen, t0.Add(time.Duration(i)*time.Minute)); got != st.want {
			t.Errorf("%s: kind %q, want %q", st.name, got, st.want)
		}
	}
	v := g.view("node-2")
	if v == nil {
		t.Fatal("view nil after generations")
	}
	if want := map[string]int64{GenReboot: 1, GenAgentRestart: 1}; !reflect.DeepEqual(v.Changes, want) {
		t.Errorf("changes %v, want %v", v.Changes, want)
	}
	if v.BootID != bootB || !v.AgentStart.Equal(s3) || !v.FirstSeen.Equal(t0) || !v.LastSeen.Equal(t0.Add(6*time.Minute)) {
		t.Errorf("view %+v", v)
	}
	if lc := v.LastChange; lc == nil || lc.Kind != GenReboot || lc.FromBootID != bootA || lc.ToBootID != bootB || !lc.FromAgentStart.Equal(s2) || !lc.ToAgentStart.Equal(s3) {
		t.Errorf("last change %+v", v.LastChange)
	}
	if g.view("node-1") != nil {
		t.Error("node-1 never reported a generation: view should be nil")
	}

	// Unknown boot id on either side: only the start decides.
	var h generationTracker
	h.record("node-3", &agent.Generation{AgentStart: s1}, t0)
	if got := h.record("node-3", &agent.Generation{BootID: bootA, AgentStart: s1}, t0); got != "" {
		t.Errorf("boot id fill-in: kind %q, want none", got)
	}
	if v := h.view("node-3"); v.BootID != bootA {
		t.Errorf("boot id not filled in: %q", v.BootID)
	}
	if got := h.record("node-3", &agent.Generation{AgentStart: s2}, t0); got != GenAgentRestart {
		t.Errorf("unknown boot, new start: kind %q, want agent_restart", got)
	}
	if tot := h.totals(); !reflect.DeepEqual(tot, map[string]int64{GenReboot: 0, GenAgentRestart: 1}) {
		t.Errorf("totals %v", tot)
	}
}

// TestHeartbeatGenerationObserveOnly: generations travel through the real
// heartbeat handler to GET /v1/fleet hosts[].generation and to
// fleet_agent_generation_changes_total; a malformed boot id never fails a
// heartbeat; and a generation change does not alter the renewal outcome or
// the placement states the handler settles.
func TestHeartbeatGenerationObserveOnly(t *testing.T) {
	r := readFixture(t)
	r.store.snaps = append(r.store.snaps, adviseHost("node-2", 1, 8, apf(1), 5*time.Second))
	r.store.placements["pa"] = &model.Placement{PlacementID: "pa", State: model.PlRunning}
	r.store.renew = model.RenewResult{Hid: "node-2", At: t0, Outcomes: []model.RenewOutcome{{Unit: "agent-a", PlacementID: "pa", Verdict: "renewed"}}}

	send := func(min int, gen *agent.Generation) string {
		t.Helper()
		r.srv.Now = func() time.Time { return t0.Add(time.Duration(min) * time.Minute) }
		hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0, Units: []agent.UnitState{{Unit: "agent-a", Active: true}}, Generation: gen}
		w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb)
		if w.Code != 200 {
			t.Fatalf("heartbeat at +%dm: code %d %q", min, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	base := send(0, &agent.Generation{BootID: bootA, AgentStart: t0})
	send(1, nil) // an old agent: no generation, no change
	restart := send(2, &agent.Generation{BootID: bootA, AgentStart: t0.Add(2 * time.Minute)})
	send(3, &agent.Generation{BootID: strings.Repeat("z", 500), AgentStart: t0.Add(2 * time.Minute)})
	send(4, &agent.Generation{BootID: bootB, AgentStart: t0.Add(4 * time.Minute)})

	if strings.Contains(restart, "generation") || !strings.Contains(restart, `"renewed"`) || strings.Count(base, `"renewed"`) != strings.Count(restart, `"renewed"`) {
		t.Errorf("heartbeat response changed with the generation:\nbase    %s\nrestart %s", base, restart)
	}
	if p := r.store.placements["pa"]; p.State != model.PlRunning {
		t.Errorf("placement pa state %s after generation changes, want RUNNING", p.State)
	}

	doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
	var gen map[string]any
	for _, h := range doc["hosts"].([]any) {
		m := h.(map[string]any)
		switch m["hid"] {
		case "node-2":
			gen, _ = m["generation"].(map[string]any)
		case "node-1":
			if m["generation"] != nil {
				t.Errorf("node-1 sent no heartbeat: generation %v, want null", m["generation"])
			}
		}
	}
	if gen == nil {
		t.Fatal("node-2 generation missing from /v1/fleet")
	}
	if want := map[string]any{"reboot": 1.0, "agent_restart": 1.0}; !reflect.DeepEqual(gen["changes"], want) {
		t.Errorf("changes %v, want %v", gen["changes"], want)
	}
	if gen["boot_id"] != bootB || gen["first_seen"] != "2026-11-08T01:30:00Z" || gen["last_seen"] != "2026-11-08T01:34:00Z" {
		t.Errorf("generation %v", gen)
	}
	if lc, _ := gen["last_change"].(map[string]any); lc["kind"] != "reboot" || lc["from_boot_id"] != bootA || lc["to_boot_id"] != bootB {
		t.Errorf("last_change %v", gen["last_change"])
	}

	r.srv.Store = &gaugeStore{fakeStore: r.store}
	body := r.do("GET", "/metrics", addrMobile, nil).Body.String()
	for _, line := range []string{
		`fleet_agent_generation_changes_total{kind="reboot"} 1`,
		`fleet_agent_generation_changes_total{kind="agent_restart"} 1`,
	} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("metrics missing %q", line)
		}
	}
	if strings.Contains(body, bootA) || strings.Contains(body, `generation_changes_total{hid=`) {
		t.Error("metrics leak a boot id or host label")
	}
}
