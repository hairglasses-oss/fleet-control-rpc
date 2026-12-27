package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func sp(s string) *string { return &s }
func np(n int) *int       { return &n }

func hotEntry(pid int, comm string, cpu int) model.HotProcEntry {
	etimes := int64(187412)
	start := time.Date(2026, 11, 9, 21, 14, 5, 0, time.UTC)
	return model.HotProcEntry{
		Pid: pid, Start: &start, CPUPct: &cpu, Comm: sp(comm), Argv0: sp(comm), Etimes: &etimes,
		Cgroup: sp("/user.slice/user-1000.slice/session-3.scope"), Sigcgt: sp("0000000000010002"),
	}
}

// TestHotProcOf: absent, error, observed-0, observed-N, stale; the null rules.
func TestHotProcOf(t *testing.T) {
	fresh := t0.Add(-time.Minute)
	old := t0.Add(-model.LabelsFreshFor - time.Second)
	edge := t0.Add(-model.LabelsFreshFor)
	tests := []struct {
		name string
		f    model.HostFacts
		want string // the JSON
	}{
		{"never reported", model.HostFacts{}, `{"state":"absent","reason":"no_hotproc_state","count":null,"closing_scope_count":null,"top":null,"young_count":null,"young_top":null,"observed_at":null,"stale":false}`},
		{
			"error",
			model.HostFacts{HotProc: &model.HotProc{State: "error", Reason: "pid_limit", ObservedAt: fresh}},
			`{"state":"error","reason":"pid_limit","count":null,"closing_scope_count":null,"top":null,"young_count":null,"young_top":null,"observed_at":"2026-11-08T01:29:00Z","stale":false}`,
		},
		{
			"observed zero",
			model.HostFacts{HotProc: &model.HotProc{State: "observed", Count: np(0), ClosingScopeCount: np(0), Top: []model.HotProcEntry{}, ObservedAt: fresh}},
			`{"state":"observed","count":0,"closing_scope_count":0,"top":[],"young_count":null,"young_top":null,"observed_at":"2026-11-08T01:29:00Z","stale":false}`,
		},
		{
			"observed zero, closing unknown",
			model.HostFacts{HotProc: &model.HotProc{State: "observed", Count: np(0), Top: []model.HotProcEntry{}, ObservedAt: fresh}},
			`{"state":"observed","count":0,"closing_scope_count":null,"top":[],"young_count":null,"young_top":null,"observed_at":"2026-11-08T01:29:00Z","stale":false}`,
		},
		{
			"observed N",
			model.HostFacts{HotProc: &model.HotProc{
				State: "observed", Count: np(36), ClosingScopeCount: np(34), TopUnparsed: 1,
				Top: []model.HotProcEntry{hotEntry(2840113, "codex", 97)}, ObservedAt: fresh,
			}},
			`{"state":"observed","count":36,"closing_scope_count":34,"top":[{"pid":2840113,"start":"2026-11-09T21:14:05Z","cpu_pct":97,"comm":"codex","argv0":"codex","etimes":187412,"cgroup":"/user.slice/user-1000.slice/session-3.scope","sigcgt":"0000000000010002"}],"top_unparsed":1,"young_count":null,"young_top":null,"observed_at":"2026-11-08T01:29:00Z","stale":false}`,
		},
		{
			"stale",
			model.HostFacts{HotProc: &model.HotProc{State: "observed", Count: np(2), Top: []model.HotProcEntry{}, ObservedAt: old}},
			`{"state":"observed","count":2,"closing_scope_count":null,"top":[],"young_count":null,"young_top":null,"observed_at":"2026-11-08T01:26:59Z","stale":true}`,
		},
		{
			"exactly at the limit is fresh",
			model.HostFacts{HotProc: &model.HotProc{State: "error", Reason: "deadline", ObservedAt: edge}},
			`{"state":"error","reason":"deadline","count":null,"closing_scope_count":null,"top":null,"young_count":null,"young_top":null,"observed_at":"2026-11-08T01:27:00Z","stale":false}`,
		},
		{
			"observed with no count is an error, never 0",
			model.HostFacts{HotProc: &model.HotProc{State: "observed", ObservedAt: fresh}},
			`{"state":"error","reason":"invalid_state","count":null,"closing_scope_count":null,"top":null,"young_count":null,"young_top":null,"observed_at":"2026-11-08T01:29:00Z","stale":false}`,
		},
		{
			"observed with the short window",
			model.HostFacts{HotProc: &model.HotProc{
				State: "observed", Count: np(0), ClosingScopeCount: np(0), Top: []model.HotProcEntry{},
				YoungCount: np(7), YoungTopUnparsed: 2, YoungTop: []model.HotProcEntry{hotEntry(4100, "codex", 88)}, ObservedAt: fresh,
			}},
			`{"state":"observed","count":0,"closing_scope_count":0,"top":[],"young_count":7,"young_top":[{"pid":4100,"start":"2026-11-09T21:14:05Z","cpu_pct":88,"comm":"codex","argv0":"codex","etimes":187412,"cgroup":"/user.slice/user-1000.slice/session-3.scope","sigcgt":"0000000000010002"}],"young_top_unparsed":2,"observed_at":"2026-11-08T01:29:00Z","stale":false}`,
		},
		{
			"observed, young window zero",
			model.HostFacts{HotProc: &model.HotProc{State: "observed", Count: np(0), Top: []model.HotProcEntry{}, YoungCount: np(0), YoungTop: []model.HotProcEntry{}, ObservedAt: fresh}},
			`{"state":"observed","count":0,"closing_scope_count":null,"top":[],"young_count":0,"young_top":[],"observed_at":"2026-11-08T01:29:00Z","stale":false}`,
		},
		{
			"error hides a stored young window",
			model.HostFacts{HotProc: &model.HotProc{State: "error", Reason: "deadline", YoungCount: np(3), ObservedAt: fresh}},
			`{"state":"error","reason":"deadline","count":null,"closing_scope_count":null,"top":null,"young_count":null,"young_top":null,"observed_at":"2026-11-08T01:29:00Z","stale":false}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(hotProcOf(tc.f, t0))
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != tc.want {
				t.Errorf("got  %s\nwant %s", b, tc.want)
			}
		})
	}
}

func hotFixture(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, &fakeLauncher{})
	mk := func(hid string) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: model.TagAgentHost, State: model.HostActive}}
	}
	r.store.snaps = []model.HostSnapshot{mk("node-1"), mk("node-2"), mk("node-3")}
	r.srv.Store = &factsStore{fakeStore: r.store, facts: map[string]model.HostFacts{
		"node-1": {HotProc: &model.HotProc{
			State: "observed", Count: np(3), ClosingScopeCount: np(1),
			Top: []model.HotProcEntry{hotEntry(11, "codex", 98), hotEntry(12, "bash", 50)}, ObservedAt: t0.Add(-time.Minute),
		}},
		"node-2": {HotProc: &model.HotProc{State: "observed", Count: np(0), Top: []model.HotProcEntry{}, ObservedAt: t0.Add(-time.Hour)}},
		// node-3: no hotproc.state
	}}
	return r
}

func hotRow(t *testing.T, row any) map[string]any {
	t.Helper()
	hp, ok := row.(map[string]any)["hotproc"].(map[string]any)
	if !ok {
		t.Fatalf("no hotproc object in %v", row)
	}
	return hp
}

// TestHotProcRoutes: the row shape through GET /v1/hosts and GET /v1/fleet.
func TestHotProcRoutes(t *testing.T) {
	r := hotFixture(t)
	for _, path := range []string{"/v1/hosts", "/v1/fleet"} {
		doc := getDoc(t, r, path, addrMobile, 200)
		hosts := doc["hosts"].([]any)
		if len(hosts) != 3 {
			t.Fatalf("%s: %d hosts", path, len(hosts))
		}
		a, b, c := hotRow(t, hosts[0]), hotRow(t, hosts[1]), hotRow(t, hosts[2])
		if a["state"] != "observed" || a["count"] != 3.0 || a["closing_scope_count"] != 1.0 || len(a["top"].([]any)) != 2 || a["stale"] != false {
			t.Errorf("%s node-1: %v", path, a)
		}
		if b["state"] != "observed" || b["count"] != 0.0 || len(b["top"].([]any)) != 0 || b["stale"] != true {
			t.Errorf("%s node-2 (observed 0, an hour old): %v", path, b)
		}
		if c["state"] != "absent" || c["count"] != nil || c["top"] != nil || c["closing_scope_count"] != nil {
			t.Errorf("%s node-3 (absent) must carry null count, top and closing_scope_count: %v", path, c)
		}
	}
}

// TestHotProcAbsentNeverZero: the raw body of an absent host has no "count":0.
func TestHotProcAbsentNeverZero(t *testing.T) {
	r := hotFixture(t)
	w := r.do("GET", "/v1/fleet", addrMobile, nil)
	var doc struct {
		Hosts []struct {
			Hotproc json.RawMessage `json:"hotproc"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	got := string(doc.Hosts[2].Hotproc)
	if strings.Contains(got, `"count":0`) || !strings.Contains(got, `"count":null`) || !strings.Contains(got, `"state":"absent"`) {
		t.Errorf("absent row: %s", got)
	}
}

// TestHotProcNoReader: a store that cannot read host facts leaves /v1/hosts
// without the key and /v1/fleet with null.
func TestHotProcNoReader(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{{Host: model.Host{Hid: "node-1", RegistryName: "a1", Tag: model.TagAgentHost, State: model.HostActive}}}
	hosts := getDoc(t, r, "/v1/hosts", addrMobile, 200)["hosts"].([]any)
	if _, ok := hosts[0].(map[string]any)["hotproc"]; ok {
		t.Error("hotproc present on /v1/hosts without a facts reader")
	}
	fl := getDoc(t, r, "/v1/fleet", addrMobile, 200)["hosts"].([]any)
	if v, ok := fl[0].(map[string]any)["hotproc"]; !ok || v != nil {
		t.Errorf("fleet hotproc = %v (present=%v), want null", v, ok)
	}
}
