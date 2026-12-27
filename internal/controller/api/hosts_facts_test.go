package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// factsStore adds the optional model.HostFactsReader to the fake store.
type factsStore struct {
	*fakeStore
	facts map[string]model.HostFacts
}

func (f *factsStore) HostFacts(_ context.Context, hid string) (model.HostFacts, error) {
	return f.facts[hid], nil
}

func tpFacts(t time.Time) *time.Time { return &t }

func getHostsDoc(t *testing.T, r *rig) (map[string]json.RawMessage, []map[string]json.RawMessage, string) {
	t.Helper()
	w := r.do("GET", "/v1/hosts", addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("code %d", w.Code)
	}
	var top map[string]json.RawMessage
	var doc struct {
		Hosts []map[string]json.RawMessage `json:"hosts"`
	}
	if json.Unmarshal(w.Body.Bytes(), &top) != nil || json.Unmarshal(w.Body.Bytes(), &doc) != nil {
		t.Fatalf("bad json %s", w.Body.String())
	}
	return top, doc.Hosts, w.Body.String()
}

// TestHostsFacts: compositor, host_map and claude_slot render per host; the
// host map ages from its mtime at read time (rig clock 2026-11-08T01:30:00Z).
func TestHostsFacts(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{
		{Host: model.Host{Hid: "node-1", RegistryName: "a1", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-2", RegistryName: "a2", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-3", RegistryName: "a3", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-4", RegistryName: "a4", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-5", RegistryName: "a5", Tag: model.TagAgentHost, State: model.HostActive}},
	}
	obs := time.Date(2026, 11, 8, 1, 20, 0, 0, time.UTC)
	r.srv.Store = &factsStore{fakeStore: r.store, facts: map[string]model.HostFacts{
		"node-1": {
			Compositor: "niri", HostMapMtime: tpFacts(t0.Add(-180 * time.Second)),
			ClaudeSlot: &model.ClaudeSlot{Slot: "acct-03", SlotSource: "install_record", AuthMethod: "claude.ai", EmailSHA8: "0a1b2c3d", Forced: true, Source: "auth_status", ObservedAt: obs},
		},
		"node-2": {
			Compositor: "unknown", HostMapMtime: tpFacts(t0.Add(-181 * time.Second)),
			ClaudeSlot: &model.ClaudeSlot{Source: "unknown", ObservedAt: obs},
		},
		"node-3": {Compositor: "none", HostMapAbsent: true},
		"node-4": {HostMapMtime: tpFacts(t0.Add(time.Minute))}, // host clock ahead
		// node-5: never reported
	}}
	_, hosts, body := getHostsDoc(t, r)
	want := map[string]map[string]string{
		"node-1": {
			"compositor":  `"niri"`,
			"host_map":    `{"age_s":180,"state":"fresh"}`,
			"claude_slot": `{"slot":"acct-03","slot_source":"install_record","auth_method":"claude.ai","email_sha8":"0a1b2c3d","forced":true,"source":"auth_status","observed_at":"2026-11-08T01:20:00Z"}`,
		},
		"node-2": {
			"compositor":  `"unknown"`,
			"host_map":    `{"age_s":181,"state":"stale"}`,
			"claude_slot": `{"slot":"","auth_method":"","email_sha8":"","forced":false,"source":"unknown","observed_at":"2026-11-08T01:20:00Z"}`,
		},
		"node-3": {"compositor": `"none"`, "host_map": `{"state":"not_applicable"}`},
		"node-4": {"host_map": `{"age_s":0,"state":"fresh"}`},
		"node-5": {},
	}
	for i, hid := range []string{"node-1", "node-2", "node-3", "node-4", "node-5"} {
		for _, k := range []string{"compositor", "host_map", "claude_slot"} {
			got, present := hosts[i][k]
			w, wantPresent := want[hid][k]
			if present != wantPresent || (present && string(got) != w) {
				t.Errorf("%s %s = %s (present=%v), want %s (present=%v)", hid, k, got, present, w, wantPresent)
			}
		}
	}
	if strings.Contains(body, "@") {
		t.Fatalf("an @ in /v1/hosts: %s", body)
	}
}

// TestHostsFactsAbsentWithoutReader: a store with no HostFactsReader still
// serves /v1/hosts, with none of the three keys.
func TestHostsFactsAbsentWithoutReader(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{{Host: model.Host{Hid: "node-1", RegistryName: "a1", Tag: model.TagAgentHost, State: model.HostActive}}}
	_, hosts, _ := getHostsDoc(t, r)
	for _, k := range []string{"compositor", "host_map", "claude_slot"} {
		if _, ok := hosts[0][k]; ok {
			t.Errorf("%s present without a facts reader", k)
		}
	}
}

// TestHostsStateCounts: the response stays an object; state_counts is a
// sibling of hosts with a key for every known state.
func TestHostsStateCounts(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	mk := func(hid, st string) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: model.TagAgentHost, State: st}}
	}
	r.store.snaps = []model.HostSnapshot{
		mk("node-1", model.HostActive), mk("node-2", model.HostActive), mk("node-3", model.HostDraining),
		mk("node-4", model.HostOffline), mk("node-5", model.HostUnverified), mk("node-6", model.HostUnverified),
	}
	top, hosts, _ := getHostsDoc(t, r)
	var got map[string]int
	if err := json.Unmarshal(top["state_counts"], &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"active": 2, "draining": 1, "mobile": 0, "offline": 1, "unverified": 2}
	if len(got) != len(want) {
		t.Fatalf("state_counts %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("state_counts[%s] = %d, want %d", k, got[k], v)
		}
	}
	total := 0
	for _, v := range got {
		total += v
	}
	if total != len(hosts) {
		t.Errorf("counts sum %d, hosts %d", total, len(hosts))
	}
	for _, k := range []string{"schema", "generated_at", "hosts"} { // existing keys intact
		if _, ok := top[k]; !ok {
			t.Errorf("top-level key %s missing", k)
		}
	}
}

// TestHostsStateCountsEmpty: with no hosts every state is present at zero.
func TestHostsStateCountsEmpty(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{}
	top, _, _ := getHostsDoc(t, r)
	if got := string(top["state_counts"]); got != `{"active":0,"draining":0,"mobile":0,"offline":0,"unverified":0}` {
		t.Fatalf("state_counts %s", got)
	}
}

// TestHostMapNotApplicableOffNiri: a known non-niri compositor makes the
// host-map age meaningless; unknown or unreported keeps fresh/stale/absent.
func TestHostMapNotApplicableOffNiri(t *testing.T) {
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	old := now.Add(-19 * time.Hour)
	cases := []struct {
		comp   string
		mtime  *time.Time
		absent bool
		want   string
	}{
		{"niri", &old, false, "stale"},
		{"kwin", &old, false, "not_applicable"},
		{"hyprland", &old, false, "not_applicable"},
		{"gnome", nil, true, "not_applicable"},
		{"unknown", &old, false, "stale"},
		{"", &old, false, "stale"},
		{"", nil, true, "absent"},
	}
	for _, c := range cases {
		v := hostMapOf(model.HostFacts{Compositor: c.comp, HostMapMtime: c.mtime, HostMapAbsent: c.absent}, now)
		if v == nil || v.State != c.want {
			t.Errorf("compositor %q: %+v, want state %s", c.comp, v, c.want)
		}
		if c.mtime != nil && (v == nil || v.AgeS == nil || *v.AgeS != int64(19*3600)) {
			t.Errorf("compositor %q: age_s %+v", c.comp, v)
		}
	}
}

func TestHostsLanIPAndSiteOptional(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{
		{Host: model.Host{Hid: "node-1", RegistryName: "studio-host", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-2", RegistryName: "studio-host-2", LanIP: "198.51.100.144", Site: "home-site", Tag: model.TagAgentHost, State: model.HostActive}},
	}
	_, hosts, _ := getHostsDoc(t, r)
	if _, ok := hosts[0]["lan_ip"]; ok {
		t.Fatalf("empty lan_ip must be omitted: %v", hosts[0])
	}
	if _, ok := hosts[0]["site"]; ok {
		t.Fatalf("empty site must be omitted: %v", hosts[0])
	}
	if string(hosts[1]["lan_ip"]) != `"198.51.100.144"` || string(hosts[1]["site"]) != `"home-site"` {
		t.Fatalf("got lan_ip=%s site=%s", hosts[1]["lan_ip"], hosts[1]["site"])
	}
}

func boolPtr(b bool) *bool { return &b }

func TestHostsAndFleetExposeComputeUnit(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{
		{Host: model.Host{Hid: "node-1", RegistryName: "a1", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-2", RegistryName: "a2", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-3", RegistryName: "a3", Tag: model.TagAgentHost, State: model.HostActive}},
	}
	obs := time.Date(2026, 11, 17, 21, 0, 0, 0, time.UTC)
	r.srv.Store = &factsStore{fakeStore: r.store, facts: map[string]model.HostFacts{
		"node-1": {
			ComputeUnit: &model.ComputeUnit{
				Schema:              model.ComputeUnitSchema,
				KVMAvailable:        boolPtr(true),
				CgroupIODelegated:   boolPtr(true),
				ComputeUnitTier:     model.ComputeUnitTierKVMFirecracker,
				ADOTCollectorActive: boolPtr(true),
				ObservedAt:          obs,
			},
		},
		"node-2": {
			ComputeUnit: &model.ComputeUnit{
				Schema:              model.ComputeUnitSchema,
				KVMAvailable:        boolPtr(false),
				CgroupIODelegated:   boolPtr(true),
				ComputeUnitTier:     model.ComputeUnitTierCgroupV2Container,
				ADOTCollectorActive: boolPtr(false),
				ObservedAt:          obs,
			},
		},
	}}

	_, hosts, _ := getHostsDoc(t, r)
	wantNode1 := `{"schema":"fleet.compute-unit.v1","kvm_available":true,"cgroup_io_delegated":true,"compute_unit_tier":"tier1-kvm-firecracker","adot_collector_active":true,"observed_at":"2026-11-17T21:00:00Z"}`
	wantNode2 := `{"schema":"fleet.compute-unit.v1","kvm_available":false,"cgroup_io_delegated":true,"compute_unit_tier":"tier2-cgroup-v2-container","adot_collector_active":false,"observed_at":"2026-11-17T21:00:00Z"}`
	if got := string(hosts[0]["compute_unit"]); got != wantNode1 {
		t.Fatalf("node-1 /v1/hosts compute_unit = %s, want %s", got, wantNode1)
	}
	if got := string(hosts[1]["compute_unit"]); got != wantNode2 {
		t.Fatalf("node-2 /v1/hosts compute_unit = %s, want %s", got, wantNode2)
	}
	if _, ok := hosts[2]["compute_unit"]; ok {
		t.Fatalf("node-3 /v1/hosts compute_unit unexpectedly present: %s", hosts[2]["compute_unit"])
	}

	fw := r.do("GET", "/v1/fleet", addrMobile, nil)
	if fw.Code != 200 {
		t.Fatalf("/v1/fleet code %d", fw.Code)
	}
	var fdoc struct {
		Hosts []map[string]json.RawMessage `json:"hosts"`
	}
	if err := json.Unmarshal(fw.Body.Bytes(), &fdoc); err != nil {
		t.Fatal(err)
	}
	if got := string(fdoc.Hosts[0]["compute_unit"]); got != wantNode1 {
		t.Fatalf("node-1 /v1/fleet compute_unit = %s, want %s", got, wantNode1)
	}
	if got := string(fdoc.Hosts[1]["compute_unit"]); got != wantNode2 {
		t.Fatalf("node-2 /v1/fleet compute_unit = %s, want %s", got, wantNode2)
	}
	if _, ok := fdoc.Hosts[2]["compute_unit"]; ok {
		t.Fatalf("node-3 /v1/fleet compute_unit unexpectedly present: %s", fdoc.Hosts[2]["compute_unit"])
	}
}
