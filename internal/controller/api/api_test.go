package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

type route struct{ method, path string }

var allRoutes = []route{
	{"GET", "/v1/healthz"},
	{"GET", "/v1/hosts"},
	{"PUT", "/v1/hosts/node-2"},
	{"POST", "/v1/hosts/node-2/heartbeat"},
	{"PUT", "/v1/hosts/node-2/sessions"},
	{"PUT", "/v1/hosts/node-2/providers"},
	{"GET", "/v1/services"},
	{"POST", "/v1/run"},
	{"GET", "/v1/placements/x"},
	{"DELETE", "/v1/placements/x"},
	{"GET", "/v1/placements"},
	{"GET", "/v1/sessions"},
	{"GET", "/v1/resolve?name=node-2"},
	{"GET", "/v1/fleet"},
	{"GET", "/v1/nope"},
}

func TestFlagOffEveryRoute503(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.srv.Flag = func() bool { return false }
	r.h = r.srv.Handler()
	for _, rt := range allRoutes {
		w := r.do(rt.method, rt.path, addrNode2, `{}`)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: code %d, want 503", rt.method, rt.path, w.Code)
		}
		if got := strings.TrimSpace(w.Body.String()); got != `{"error":"FCP_MULTIHOST is not enabled"}` {
			t.Errorf("%s %s: body %q", rt.method, rt.path, got)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s %s: content-type %q", rt.method, rt.path, ct)
		}
	}
	if len(r.store.calls()) != 0 {
		t.Errorf("flag off must not reach the store")
	}
}

// calls summarises every mutating store call so a test can assert none ran.
func (f *fakeStore) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, id := range f.order {
		out = append(out, "create:"+id)
	}
	for range f.applied {
		out = append(out, "apply")
	}
	for range f.replaced {
		out = append(out, "replace")
	}
	out = append(out, f.acquires...)
	for _, s := range f.states {
		out = append(out, "state:"+s.State)
	}
	for _, rl := range f.releases {
		out = append(out, "release:"+rl.Reason)
	}
	for range f.renewed {
		out = append(out, "renew")
	}
	return out
}

func TestWhoisFailure403(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	for _, rt := range allRoutes[:3] {
		w := r.do(rt.method, rt.path, addrNobody, `{}`)
		if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != `{"error":"unknown node"}` {
			t.Errorf("%s %s: %d %q", rt.method, rt.path, w.Code, w.Body.String())
		}
	}
	// An empty node name is also unknown.
	r.srv.Whois = StaticWhois{"198.51.100.5": {Name: "  "}}
	r.h = r.srv.Handler()
	if w := r.do("GET", "/v1/hosts", "198.51.100.5:1", nil); w.Code != http.StatusForbidden {
		t.Errorf("empty name: %d", w.Code)
	}
	r.srv.Whois = nil
	r.h = r.srv.Handler()
	if w := r.do("GET", "/v1/hosts", addrNode2, nil); w.Code != http.StatusForbidden {
		t.Errorf("nil whois: %d", w.Code)
	}
}

func TestNodeFromContext(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	if _, ok := NodeFrom(t.Context()); ok {
		t.Error("NodeFrom on a bare context must be false")
	}
	w := r.do("GET", "/v1/healthz", addrNode2, nil)
	body := decode(t, w)
	if w.Code != 200 || body["ok"] != true || body["now"] != "2026-11-08T01:30:00Z" {
		t.Errorf("healthz %d %v", w.Code, body)
	}
}

func TestHostAuthorisationOnWrites(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.hosts["node-1"] = model.Host{Hid: "node-1", RegistryName: "studio-host", Tag: model.TagAgentHost}
	rep := agent.HostReport{Schema: agent.SchemaHost, Hid: "node-2", Tag: "agent-host", Report: probe.Report{Schema: probe.Schema, Host: "node-2"}}
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0}
	ss := model.SessionsBody{Schema: model.SchemaSessions, Host: "node-2", ObservedAt: t0}
	writes := []struct {
		name, method, path string
		body               any
	}{
		{"host", "PUT", "/v1/hosts/node-2", rep},
		{"heartbeat", "POST", "/v1/hosts/node-2/heartbeat", hb},
		{"sessions", "PUT", "/v1/hosts/node-2/sessions", ss},
		{"unregistered hid", "PUT", "/v1/hosts/ghost", rep},
	}
	cases := []struct {
		name   string
		remote string
		want   int
	}{
		{"matching registry name", addrNode2, 0}, // success code differs per route
		{"other agent-host", addrNode1, 403},
		{"mobile tag", addrMobile, 403},
	}
	for _, wr := range writes {
		for _, c := range cases {
			w := r.do(wr.method, wr.path, c.remote, wr.body)
			if wr.name == "unregistered hid" {
				hid := strings.Split(wr.path, "/")[3]
				node := map[string]string{addrNode1: "studio-host", addrNode2: "studio-host-2", addrMobile: "laptop"}[c.remote]
				why := "unknown hid"
				if c.remote == addrMobile {
					why = "untagged (needs tag:agent-host)"
				}
				if w.Code != 403 || strings.TrimSpace(w.Body.String()) != `{"error":"node `+node+` is not host `+hid+`: `+why+`"}` {
					t.Errorf("%s/%s: %d %q", wr.name, c.name, w.Code, w.Body.String())
				}
				continue
			}
			if c.want == 403 {
				hid := strings.TrimPrefix(strings.Split(wr.path, "/")[3], "")
				node := map[string]string{addrNode1: "studio-host", addrMobile: "laptop"}[c.remote]
				why := map[string]string{
					addrNode1:  "name mismatch (host " + hid + " is registry name studio-host-2)",
					addrMobile: "untagged (needs tag:agent-host)",
				}[c.remote]
				if w.Code != 403 || strings.TrimSpace(w.Body.String()) != `{"error":"node `+node+` is not host `+hid+`: `+why+`"}` {
					t.Errorf("%s/%s: %d %q", wr.name, c.name, w.Code, w.Body.String())
				}
				continue
			}
			if w.Code != 204 && w.Code != 200 {
				t.Errorf("%s/%s: %d %q", wr.name, c.name, w.Code, w.Body.String())
			}
		}
	}
	// Name match against the hid, case-insensitively, also authorises.
	r.srv.Whois = StaticWhois{"198.51.100.2": {Name: "NODE-2", Tags: []string{"tag:agent-host"}}}
	r.h = r.srv.Handler()
	if w := r.do("PUT", "/v1/hosts/node-2", addrNode2, rep); w.Code != 204 {
		t.Errorf("hid match: %d %q", w.Code, w.Body.String())
	}
	// GET routes accept any resolved node, including a mobile one.
	r.srv.Whois = whoisTable
	r.h = r.srv.Handler()
	if w := r.do("GET", "/v1/hosts", addrMobile, nil); w.Code != 200 {
		t.Errorf("GET /v1/hosts as mobile: %d", w.Code)
	}
}

// hostWrites returns one valid body per host-write route for node-2.
func hostWrites() []struct {
	name, method, path string
	body               any
	ok                 int
} {
	return []struct {
		name, method, path string
		body               any
		ok                 int
	}{
		{
			"host", "PUT", "/v1/hosts/node-2",
			agent.HostReport{Schema: agent.SchemaHost, Hid: "node-2", Tag: "agent-host", Report: probe.Report{Schema: probe.Schema, Host: "node-2"}},
			204,
		},
		{
			"heartbeat", "POST", "/v1/hosts/node-2/heartbeat",
			agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0},
			200,
		},
		{
			"sessions", "PUT", "/v1/hosts/node-2/sessions",
			model.SessionsBody{Schema: model.SchemaSessions, Host: "node-2", ObservedAt: t0},
			204,
		},
	}
}

// TestHostWriteNeedsTagAndName pins both halves of authHost. The node carries
// exactly the host's RegistryName, so only the tag can refuse it: dropping the
// tag:agent-host check lets these through.
func TestHostWriteNeedsTagAndName(t *testing.T) {
	denied := []struct {
		name string
		node Node
		want string
	}{
		// tag:mobile passes the fleet-tag middleware, so authHost refuses it;
		// a node with no fleet tag is refused before any route.
		{"mobile tag, exact registry name", Node{Name: "studio-host-2", Tags: []string{"tag:mobile"}}, `{"error":"node studio-host-2 is not host node-2: untagged (needs tag:agent-host)"}`},
		{"no tags, exact registry name", Node{Name: "studio-host-2"}, `{"error":"node studio-host-2 is untagged (needs tag:agent-host, tag:svc or tag:mobile)"}`},
		{"near-miss tag, exact registry name", Node{Name: "studio-host-2", Tags: []string{"tag:agent-hosts"}}, `{"error":"node studio-host-2 is untagged (needs tag:agent-host, tag:svc or tag:mobile)"}`},
	}
	for _, d := range denied {
		t.Run(d.name, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			r.srv.Whois = StaticWhois{"198.51.100.2": d.node}
			r.h = r.srv.Handler()
			for _, wr := range hostWrites() {
				w := r.do(wr.method, wr.path, addrNode2, wr.body)
				if w.Code != http.StatusForbidden {
					t.Errorf("%s: code %d %q, want 403", wr.name, w.Code, w.Body.String())
				}
				if got := strings.TrimSpace(w.Body.String()); got != d.want {
					t.Errorf("%s: body %q", wr.name, got)
				}
			}
			if c := r.store.calls(); len(c) != 0 {
				t.Errorf("a refused write reached the store: %v", c)
			}
		})
	}

	// The registry name is compared case-insensitively (strings.EqualFold).
	t.Run("registry name in other case", func(t *testing.T) {
		r := newRig(t, &fakeLauncher{})
		r.srv.Whois = StaticWhois{"198.51.100.2": {Name: "STUDIO-HOST-2", Tags: []string{"tag:agent-host"}}}
		r.h = r.srv.Handler()
		for _, wr := range hostWrites() {
			if w := r.do(wr.method, wr.path, addrNode2, wr.body); w.Code != wr.ok {
				t.Errorf("%s: code %d %q, want %d", wr.name, w.Code, w.Body.String(), wr.ok)
			}
		}
		if len(r.store.applied) != 1 || len(r.store.renewed) != 1 || len(r.store.replaced) != 1 {
			t.Errorf("applied %d renewed %d replaced %d", len(r.store.applied), len(r.store.renewed), len(r.store.replaced))
		}
	})

	// A re-provisioned host keeps its hid and lists its live tailnet hostname
	// as a registry alias (hid workstation-alpha, alias studio-host-5): a tagged node with
	// that name is the host. The three controls use the same node name, so
	// only the alias index for THIS hid, plus the tag, can admit it.
	const alias = "studio-host-renamed"
	aliasNode := Node{Name: "STUDIO-HOST-Renamed", Tags: []string{"tag:agent-host"}}
	t.Run("registry alias of the hid as node name", func(t *testing.T) {
		r := newRig(t, &fakeLauncher{})
		r.srv.Whois = StaticWhois{"198.51.100.2": aliasNode}
		r.srv.Aliases = AliasIndex{"node-2": {alias}}
		r.h = r.srv.Handler()
		for _, wr := range hostWrites() {
			if w := r.do(wr.method, wr.path, addrNode2, wr.body); w.Code != wr.ok {
				t.Errorf("%s: code %d %q, want %d", wr.name, w.Code, w.Body.String(), wr.ok)
			}
		}
		if len(r.store.applied) != 1 || len(r.store.renewed) != 1 || len(r.store.replaced) != 1 {
			t.Errorf("applied %d renewed %d replaced %d", len(r.store.applied), len(r.store.renewed), len(r.store.replaced))
		}
	})
	aliasDenied := []struct {
		name    string
		node    Node
		aliases AliasIndex
		want    string
	}{
		{"alias name, no alias index", aliasNode, nil, `{"error":"node STUDIO-HOST-Renamed is not host node-2: name mismatch (host node-2 is registry name studio-host-2)"}`},
		{"alias of another hid", aliasNode, AliasIndex{"node-1": {alias}}, `{"error":"node STUDIO-HOST-Renamed is not host node-2: name mismatch (host node-2 is registry name studio-host-2)"}`},
		{"alias name, mobile tag", Node{Name: alias, Tags: []string{"tag:mobile"}}, AliasIndex{"node-2": {alias}}, `{"error":"node studio-host-renamed is not host node-2: untagged (needs tag:agent-host)"}`},
	}
	for _, d := range aliasDenied {
		t.Run(d.name, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			r.srv.Whois = StaticWhois{"198.51.100.2": d.node}
			r.srv.Aliases = d.aliases
			r.h = r.srv.Handler()
			for _, wr := range hostWrites() {
				w := r.do(wr.method, wr.path, addrNode2, wr.body)
				if w.Code != http.StatusForbidden {
					t.Errorf("%s: code %d %q, want 403", wr.name, w.Code, w.Body.String())
				}
				if got := strings.TrimSpace(w.Body.String()); got != d.want {
					t.Errorf("%s: body %q", wr.name, got)
				}
			}
			if c := r.store.calls(); len(c) != 0 {
				t.Errorf("a refused write reached the store: %v", c)
			}
		})
	}
}

// TestTrailingDataAfterJSONIs400 sends a complete valid body followed by more
// input. Each route also gets its untouched body as a control, so the 400 can
// only come from the trailing bytes.
func TestTrailingDataAfterJSONIs400(t *testing.T) {
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	routes := []struct {
		name, method, path string
		body               string
		ok                 int
	}{
		{"run", "POST", "/v1/run", enc(runReq(nil)), 201},
	}
	for _, wr := range hostWrites() {
		routes = append(routes, struct {
			name, method, path string
			body               string
			ok                 int
		}{wr.name, wr.method, wr.path, enc(wr.body), wr.ok})
	}
	for _, rt := range routes {
		for _, tail := range []string{` {"extra":1}`, ` garbage`, "\n[]"} {
			t.Run(rt.name+strings.TrimSpace(tail), func(t *testing.T) {
				mk := func() *rig {
					return rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
				}
				ctl := mk()
				remote := addrNode2
				if rt.name == "run" {
					remote = addrNode1
				}
				if w := ctl.do(rt.method, rt.path, remote, rt.body); w.Code != rt.ok {
					t.Fatalf("control: code %d %q, want %d", w.Code, w.Body.String(), rt.ok)
				}
				r := mk()
				w := r.do(rt.method, rt.path, remote, rt.body+tail)
				if w.Code != http.StatusBadRequest {
					t.Errorf("code %d %q, want 400", w.Code, w.Body.String())
				}
				if c := r.store.calls(); len(c) != 0 {
					t.Errorf("a malformed body reached the store: %v", c)
				}
				if len(r.placer.reqs) != 0 {
					t.Error("a malformed body reached the placer")
				}
			})
		}
	}
}

func TestGetHostsShape(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	verified := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	hb := time.Date(2026, 11, 8, 1, 29, 45, 0, time.UTC)
	lo := time.Date(2026, 11, 8, 1, 29, 30, 0, time.UTC)
	seen := time.Date(2026, 11, 8, 1, 29, 50, 0, time.UTC)
	mk := func(v string, at time.Time) model.Label { return model.Label{Value: v, ObservedAt: at} }
	psi60 := 12.5
	r.store.snaps = []model.HostSnapshot{
		{ // listed second on purpose: the reply sorts by hid
			Host: model.Host{Hid: "node-3", RegistryName: "studio-host-3", Tag: model.TagMobile, State: model.HostUnverified},
		},
		{
			Host: model.Host{
				Hid: "node-2", RegistryName: "studio-host-2", MagicDNS: "studio-host-2.example.invalid", TailnetIP: "198.51.100.2",
				Tag: model.TagAgentHost, State: model.HostActive, VerifiedAt: &verified, LastHeartbeat: &hb, AgentVersion: "0.1.0",
			},
			Labels: map[string]model.Label{
				"cpu":  mk("perf", lo.Add(-time.Second)),
				"mem":  mk("l", lo),
				"gpu":  mk("unknown:nvidia-smi not found", lo),
				"host": mk("alwayson", lo),
				"net":  mk("direct", lo),
				"st":   mk("local, home", lo),
			},
			Leases:     []model.Lease{{Hid: "node-2", SlotIndex: 0, PlacementID: "p1", Unit: "agent-p1"}},
			SeatsTotal: 4, SeatsFree: 3,
			Load1: 8, NProc: 32, Pressure: model.Pressure{CPUSomeAvg60: &psi60},
		},
	}
	r.store.sessions["node-2"] = []model.Session{
		{
			SessionID: "s-1", Name: "api-worker", NameSource: "tmux", Tool: "claude", Kind: "interactive", Status: "busy",
			Cwd: "/abs/path", Pid: 1234, Tmux: "agent-p1", JobID: "p1", Inbox: "uds", SeenAt: seen,
		},
		{SessionID: "s-2", Tool: "codex", Inbox: "/run/user/1000/cc-socks/9.sock", SeenAt: seen.Add(-5 * time.Second)},
	}
	r.store.stale["node-2"] = true
	w := r.do("GET", "/v1/hosts", addrMobile, nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("code %d ct %q", w.Code, w.Header().Get("Content-Type"))
	}
	want := `{"schema":"fleet.hosts.v1","generated_at":"2026-11-08T01:30:00Z","hosts":[
	 {"hid":"node-2","registry_name":"studio-host-2","magicdns":"studio-host-2.example.invalid","tailnet_ip":"198.51.100.2","excluded":false,
	  "tags":["tag:agent-host"],"state":"active","verified":true,"verified_at":"2026-11-08T01:00:00Z",
	  "labels":{"cpu":"perf","mem":"l","gpu":null,"host":"alwayson","net":"direct","st":["local","home"]},
	  "labels_observed_at":"2026-11-08T01:29:30Z",
	  "seats":{"total":4,"leased":1,"free":3},"heartbeat_at":"2026-11-08T01:29:45Z","lease_ttl_s":90,"liveness":"FRESH","lost_after_s":600,
	  "load":{"load1":8,"nproc":32,"per_cpu":0.25,"cpu_some_avg10":null,"cpu_some_avg60":12.5,"mem_some_avg10":null,"io_some_avg10":null,
	   "observed_at":"2026-11-08T01:29:45Z","age_s":15,"fresh":true,"live_sessions":null},
	  "agent_version":"0.1.0","deploy":{"state":"unknown","reason":"never_reported"},"sessions_observed_at":"2026-11-08T01:29:50Z","sessions_stale":true,
	  "sessions":[
	   {"session_id":"s-1","name":"api-worker","name_source":"tmux","tool":"claude","kind":"interactive","status":"busy",
	    "cwd":"/abs/path","pid":1234,"tmux":"agent-p1","job_id":"p1","inbox":"uds","seen_at":"2026-11-08T01:29:50Z"},
	   {"session_id":"s-2","tool":"codex","inbox":"none","seen_at":"2026-11-08T01:29:45Z"}],
	  "providers":{"claude":{"state":"unknown","reason":"no report","since":null,"until":null},"codex":{"state":"unknown","reason":"no report","since":null,"until":null}}},
	 {"hid":"node-3","registry_name":"studio-host-3","excluded":false,"tags":["tag:mobile"],"state":"unverified","verified":false,"verified_at":null,
	  "labels":{},"labels_observed_at":null,"seats":{"total":0,"leased":0,"free":0},"heartbeat_at":null,"lease_ttl_s":90,"liveness":"NEVER","lost_after_s":600,
	  "deploy":{"state":"unknown","reason":"never_reported"},"sessions_observed_at":null,"sessions_stale":false,"sessions":[],
	  "providers":{"claude":{"state":"unknown","reason":"no report","since":null,"until":null},"codex":{"state":"unknown","reason":"no report","since":null,"until":null}}}],
	"state_counts":{"active":1,"draining":0,"mobile":0,"offline":0,"unverified":1}}`
	var got, exp any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &exp); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, exp) {
		g, _ := json.MarshalIndent(got, "", " ")
		e, _ := json.MarshalIndent(exp, "", " ")
		t.Errorf("hosts document differs\n got: %s\nwant: %s", g, e)
	}
	if bytes.Contains(w.Body.Bytes(), []byte("cc-socks")) {
		t.Error("inbox path leaked")
	}
	if _, has := got.(map[string]any)["hosts"].([]any)[0].(map[string]any)["mesh"]; has {
		t.Error("mesh key must be omitted")
	}
}

func TestPutHost(t *testing.T) {
	good := agent.HostReport{Schema: agent.SchemaHost, Hid: "node-2", Tag: "agent-host", Report: probe.Report{Schema: probe.Schema, Host: "node-2"}}
	bad := func(f func(*agent.HostReport)) agent.HostReport { c := good; f(&c); return c }
	tests := []struct {
		name     string
		body     any
		applyErr error
		want     int
		applied  int
	}{
		{"ok", good, nil, 204, 1},
		{"wrong schema", bad(func(h *agent.HostReport) { h.Schema = "fleet.heartbeat.v1" }), nil, 400, 0},
		{"hid mismatch", bad(func(h *agent.HostReport) { h.Hid = "node-1" }), nil, 400, 0},
		{"bad json", `{"schema":`, nil, 400, 0},
		{"trailing data", `{} {}`, nil, 400, 0},
		{"not found", good, model.ErrNotFound, 404, 0},
		{"store error", good, errors.New("disk on fire"), 500, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			r.store.applyErr = tc.applyErr
			w := r.do("PUT", "/v1/hosts/node-2", addrNode2, tc.body)
			if w.Code != tc.want {
				t.Fatalf("code %d, want %d (%q)", w.Code, tc.want, w.Body.String())
			}
			if len(r.store.applied) != tc.applied {
				t.Errorf("applied %d, want %d", len(r.store.applied), tc.applied)
			}
			if tc.want >= 400 {
				if strings.Contains(w.Body.String(), "disk on fire") {
					t.Error("internal error text leaked")
				}
				if decode(t, w)["error"] == nil {
					t.Error("error body lacks error key")
				}
			}
		})
	}
}

func TestBodyTooLarge(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	big := `{"schema":"fleet.hosts.v1","hid":"node-2","pad":"` + strings.Repeat("a", maxBody) + `"}`
	if w := r.do("PUT", "/v1/hosts/node-2", addrNode2, big); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize: %d", w.Code)
	}
}

func TestHeartbeatReleasesOnlyRunningAbsents(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	mkAbsent := func(id, unit string) model.Lease {
		return model.Lease{Hid: "node-2", PlacementID: id, Unit: unit}
	}
	states := map[string]string{"pr": model.PlRunning, "pq": model.PlReserved, "pl": model.PlLaunching, "pu": model.PlStartUnknown, "pr2": model.PlRunning}
	for id, st := range states {
		r.store.placements[id] = &model.Placement{PlacementID: id, State: st}
	}
	r.store.renew = model.RenewResult{
		Hid: "node-2", At: t0,
		Outcomes: []model.RenewOutcome{{Unit: "agent-live", PlacementID: "pz", Verdict: "renewed"}},
		Absent: []model.Lease{
			mkAbsent("pr", "agent-pr"), mkAbsent("pq", "agent-pq"), mkAbsent("pl", "job-pl"),
			mkAbsent("pu", "agent-pu"), mkAbsent("gone", "agent-gone"), mkAbsent("pr2", "job-pr2"),
		},
	}
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0, Units: []agent.UnitState{{Unit: "agent-live", Active: true}}}
	w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb)
	if w.Code != 200 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	wantRel := []releaseCall{{"pr", "unit_absent"}, {"pr2", "unit_absent"}}
	if !reflect.DeepEqual(r.store.releases, wantRel) {
		t.Errorf("releases %v, want %v", r.store.releases, wantRel)
	}
	var res model.RenewResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	wantOut := []model.RenewOutcome{
		{Unit: "agent-live", PlacementID: "pz", Verdict: "renewed"},
		{Unit: "agent-pr", PlacementID: "pr", Verdict: "released", Reason: "unit_absent"},
		{Unit: "agent-pq", PlacementID: "pq", Verdict: "absent", Reason: "awaiting unit"},
		{Unit: "job-pl", PlacementID: "pl", Verdict: "absent", Reason: "awaiting unit"},
		{Unit: "agent-pu", PlacementID: "pu", Verdict: "absent", Reason: "awaiting unit"},
		{Unit: "agent-gone", PlacementID: "gone", Verdict: "absent", Reason: "placement unreadable"},
		{Unit: "job-pr2", PlacementID: "pr2", Verdict: "released", Reason: "unit_absent"},
	}
	if !reflect.DeepEqual(res.Outcomes, wantOut) {
		t.Errorf("outcomes\n got %+v\nwant %+v", res.Outcomes, wantOut)
	}
	if len(res.Absent) != 6 {
		t.Errorf("absent kept: %d", len(res.Absent))
	}
	if len(r.store.renewed) != 1 || r.store.renewed[0].Hid != "node-2" {
		t.Errorf("renew calls %v", r.store.renewed)
	}
}

func TestHeartbeatSettlesStartUnknown(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.placements["pu_live"] = &model.Placement{PlacementID: "pu_live", State: model.PlStartUnknown, CreatedAt: t0}
	r.store.placements["pu_absent"] = &model.Placement{PlacementID: "pu_absent", State: model.PlStartUnknown, CreatedAt: t0.Add(-2 * time.Minute)}
	r.store.renew = model.RenewResult{
		Hid: "node-2", At: t0,
		Outcomes: []model.RenewOutcome{{Unit: "agent-pu_live", PlacementID: "pu_live", Verdict: "renewed"}},
		Absent: []model.Lease{
			{Hid: "node-2", PlacementID: "pu_absent", Unit: "agent-pu_absent"},
		},
	}
	hb := agent.Heartbeat{
		Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0,
		Units: []agent.UnitState{{Unit: "agent-pu_live", Active: true}},
	}
	w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb)
	if w.Code != 200 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	if r.store.placements["pu_live"].State != model.PlRunning {
		t.Errorf("pu_live state %q, want RUNNING", r.store.placements["pu_live"].State)
	}
	if len(r.store.releases) != 0 || r.store.placements["pu_absent"].State != model.PlStartUnknown {
		t.Errorf("old absent unknown launch was settled: releases=%v state=%s", r.store.releases, r.store.placements["pu_absent"].State)
	}
}

// TestHeartbeatReleaseFailed: when releasing an absent RUNNING placement fails
// the outcome stays "absent" with reason "release failed". The store error is
// logged, not echoed to the host, and the placement is left as it was.
func TestHeartbeatReleaseFailed(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.placements["pr"] = &model.Placement{PlacementID: "pr", State: model.PlRunning}
	r.store.releaseErr = errors.New("db locked")
	r.store.renew = model.RenewResult{
		Hid: "node-2", At: t0,
		Absent: []model.Lease{{Hid: "node-2", PlacementID: "pr", Unit: "agent-pr"}},
	}
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0}
	w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb)
	if w.Code != 200 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	var res model.RenewResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	want := []model.RenewOutcome{{Unit: "agent-pr", PlacementID: "pr", Verdict: "absent", Reason: "release failed"}}
	if !reflect.DeepEqual(res.Outcomes, want) {
		t.Errorf("outcomes %+v, want %+v", res.Outcomes, want)
	}
	if !reflect.DeepEqual(r.store.releases, []releaseCall{{"pr", "unit_absent"}}) {
		t.Errorf("release attempts %v", r.store.releases)
	}
	if r.store.placements["pr"].State != model.PlRunning {
		t.Errorf("placement moved to %s despite the failed release", r.store.placements["pr"].State)
	}
	if strings.Contains(w.Body.String(), "db locked") {
		t.Error("store error text leaked to the host")
	}
	logged := false
	for _, l := range r.logs {
		logged = logged || strings.Contains(l, "release") && strings.Contains(l, "db locked") && strings.Contains(l, "pr")
	}
	if !logged {
		t.Errorf("the release error was not logged: %q", r.logs)
	}
}

func TestHeartbeatValidation(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	for name, body := range map[string]any{
		"schema": agent.Heartbeat{Schema: "x", Hid: "node-2"},
		"hid":    agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-1"},
		"json":   `[`,
	} {
		if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, body); w.Code != 400 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if len(r.store.renewed) != 0 {
		t.Error("invalid heartbeat reached Renew")
	}
	// An empty Outcomes slice is serialised as [] not null.
	r.store.renew = model.RenewResult{Hid: "node-2", At: t0}
	w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcomes":[]`) {
		t.Errorf("empty outcomes: %d %q", w.Code, w.Body.String())
	}
	r.store.renewErr = model.ErrNotFound
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2"}); w.Code != 404 {
		t.Errorf("renew not found: %d", w.Code)
	}
}

func TestPutSessions(t *testing.T) {
	good := model.SessionsBody{
		Schema: model.SchemaSessions, Host: "node-2", ObservedAt: t0,
		Sessions: []model.Session{{SessionID: "s", Tool: "claude", Inbox: "uds", SeenAt: t0}},
	}
	tests := []struct {
		name string
		body any
		err  error
		want int
		n    int
	}{
		{"ok", good, nil, 204, 1},
		{"schema", model.SessionsBody{Schema: "fleet.hosts.v1", Host: "node-2"}, nil, 400, 0},
		{"host", model.SessionsBody{Schema: model.SchemaSessions, Host: "node-1"}, nil, 400, 0},
		{"json", `nope`, nil, 400, 0},
		{"missing host", good, model.ErrNotFound, 404, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			r.store.replaceErr = tc.err
			w := r.do("PUT", "/v1/hosts/node-2/sessions", addrNode2, tc.body)
			if w.Code != tc.want || len(r.store.replaced) != tc.n {
				t.Errorf("code %d replaced %d, want %d/%d", w.Code, len(r.store.replaced), tc.want, tc.n)
			}
		})
	}
}

func TestServices(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fleet-services.json")
	r := newRig(t, &fakeLauncher{})
	r.srv.Services = NewServicesFile(path) // file absent at construction
	r.h = r.srv.Handler()

	const notReady = `{"schema":"fleet.services.v1","generated_at":null,"services":null}`
	w := r.do("GET", "/v1/services", addrMobile, nil)
	if w.Code != 503 || strings.TrimSpace(w.Body.String()) != notReady || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("absent: %d %q", w.Code, w.Body.String())
	}

	v1 := "{\n \"schema\": \"fleet.services.v1\",\n \"generated_at\": \"2026-11-08T01:00:00Z\",\n \"services\": {\"garage\": {\"endpoints\": [\"a:3900\"]}}\n}\n"
	if err := os.WriteFile(path, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.Services.Reload(); err != nil {
		t.Fatal(err)
	}
	w = r.do("GET", "/v1/services", addrMobile, nil)
	if w.Code != 200 || w.Body.String() != v1 {
		t.Fatalf("loaded: %d %q", w.Code, w.Body.String())
	}
	if _, gen, ok := r.srv.Services.Current(); !ok || gen != "2026-11-08T01:00:00Z" {
		t.Errorf("Current gen=%q ok=%v", gen, ok)
	}

	v2 := `{"schema":"fleet.services.v1","generated_at":"2026-11-08T02:00:00Z","services":{"otel":{"grpc":"x:4317"}}}`
	if err := os.WriteFile(path, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	if w = r.do("GET", "/v1/services", addrMobile, nil); w.Body.String() != v1 {
		t.Error("served new content before Reload")
	}
	if err := r.srv.Services.Reload(); err != nil {
		t.Fatal(err)
	}
	if w = r.do("GET", "/v1/services", addrMobile, nil); w.Body.String() != v2 {
		t.Errorf("after Reload: %q", w.Body.String())
	}

	bads := map[string]string{
		"array":        `[1]`,
		"wrong schema": `{"schema":"fleet.hosts.v1"}`,
		"no schema":    `{"services":{}}`,
		"not json":     `<html>`,
		"null":         `null`,
	}
	for name, content := range bads {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := r.srv.Services.Reload(); err == nil {
			t.Errorf("%s: Reload returned nil", name)
		}
		w = r.do("GET", "/v1/services", addrMobile, nil)
		if w.Code != 503 || strings.TrimSpace(w.Body.String()) != notReady {
			t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
		}
	}
	// A nil *ServicesFile is not ok rather than a panic.
	var nilf *ServicesFile
	if _, _, ok := nilf.Current(); ok {
		t.Error("nil ServicesFile reported ok")
	}
}

func TestUnknownRoute(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	if w := r.do("GET", "/v1/nope", addrNode2, nil); w.Code != 404 || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("%d %q", w.Code, w.Header().Get("Content-Type"))
	}
}
