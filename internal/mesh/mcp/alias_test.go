package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// fakeHosts serves the controller's GET /v1/hosts (fleet.hosts.v1) with the
// shape observed live: hid + registry_name, magicdns and
// tailnet_ip null.
func fakeHosts(t *testing.T, hosts ...map[string]any) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/hosts" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"schema": "fleet.hosts.v1", "hosts": hosts})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// aliasMesh is a relay config filed under MagicDNS names (as on node-1/node-2),
// with the controller knowing the hids.
func aliasMesh(t *testing.T, posts chan<- relay.Inbound) *Mesh {
	t.Helper()
	node2 := fakeRelay(t, "studio-host-2", posts)
	fcp := fakeHosts(t,
		map[string]any{"excluded": false, "hid": "node-1", "registry_name": "studio-host", "magicdns": nil, "tailnet_ip": nil},
		map[string]any{"excluded": false, "hid": "node-2", "registry_name": "studio-host-2", "magicdns": nil, "tailnet_ip": nil},
		map[string]any{"excluded": false, "hid": "node-9", "registry_name": "studio-host-9", "magicdns": nil, "tailnet_ip": nil},
	)
	cfg := relay.Config{
		Host: "studio-host", Listen: "198.51.100.1:7420", FCPURL: fcp,
		Peers: map[string]string{"studio-host-2": node2}, AllowNodes: []string{"studio-host-2"}, ReplyDir: t.TempDir(),
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := &Mesh{Cfg: cfg, SelfSession: "self-sid", SelfName: "orch", HandoffDir: filepath.Join(t.TempDir(), "handoff")}
	m.SharedHealth = sharedHealthFixture{mesh: m, verdict: "OK"}
	if err := os.MkdirAll(m.HandoffDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m.Now = func() time.Time { return time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC) }
	return m
}

func TestHidAliasResolvesToRegistryName(t *testing.T) {
	posts := make(chan relay.Inbound, 4)
	m := aliasMesh(t, posts)
	s := New("fleet-mesh", "test", m.Tools()...)

	// fleet_send_message to the hid reaches the studio-host-2 peer
	res := rpc(t, s, "tools/call", map[string]any{"name": "fleet_send_message", "arguments": map[string]any{"to": "node-2/alpha", "body": "via hid"}})
	if res["isError"] == true {
		t.Fatalf("hid alias must resolve: %v", res)
	}
	sc := res["structuredContent"].(map[string]any)
	if sc["to"] != "studio-host-2/alpha" || sc["to_requested"] != "node-2/alpha" {
		t.Fatalf("send result %v", sc)
	}
	if in := <-posts; in.Body != "via hid" {
		t.Fatalf("%+v", in)
	}

	// fleet_handoff to the hid files the copy under the canonical name
	src := filepath.Join(t.TempDir(), "bundle")
	_ = os.MkdirAll(src, 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("aaaa"), 0o644)
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_handoff", "arguments": map[string]any{"to": "node-2/alpha", "path": src}})
	sc = res["structuredContent"].(map[string]any)
	if sc["verdict"] != "COPIED" || sc["to"] != "studio-host-2/alpha" || sc["to_requested"] != "node-2/alpha" {
		t.Fatalf("handoff result %v", sc)
	}
	if dest := sc["dest"].(string); !strings.HasPrefix(dest, filepath.Join(m.HandoffDir, "node-2", "20261108T120000Z-studio-host-bundle")) {
		t.Fatalf("dest %s", dest)
	}
	if in := <-posts; !strings.Contains(in.Body, filepath.Join(m.HandoffDir, "node-2")) {
		t.Fatalf("handoff message %q", in.Body)
	}
	if _, err := os.Stat(filepath.Join(m.HandoffDir, "node-2")); err != nil {
		t.Fatalf("copy must be filed under the short hid dir node-2: %v", err)
	}

	// the canonical name keeps working unchanged, with no to_requested
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_send_message", "arguments": map[string]any{"to": "studio-host-2/alpha", "body": "direct"}})
	sc = res["structuredContent"].(map[string]any)
	if _, has := sc["to_requested"]; has || sc["to"] != "studio-host-2/alpha" {
		t.Fatalf("canonical send %v", sc)
	}
	<-posts

	// fleet_attach_hint and fleet_list_agents accept the hid too
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_attach_hint", "arguments": map[string]any{"host": "node-2", "session": "alpha"}})
	if sc := res["structuredContent"].(map[string]any); sc["host"] != "studio-host-2" || !strings.HasPrefix(sc["attach"].(string), "ssh -t studio-host-2 ") {
		t.Fatalf("attach %v", sc)
	}
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_list_agents", "arguments": map[string]any{"host": "node-2"}})
	if sc := res["structuredContent"].(map[string]any); len(sc["agents"].([]any)) != 4 || sc["agents"].([]any)[0].(map[string]any)["host"] != "studio-host-2" {
		t.Fatalf("list %v", sc)
	}
}

func TestUnroutableHostRefusedBeforeCopy(t *testing.T) {
	m := aliasMesh(t, make(chan relay.Inbound, 4))
	s := New("fleet-mesh", "test", m.Tools()...)
	src := filepath.Join(t.TempDir(), "bundle")
	_ = os.MkdirAll(src, 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("aaaa"), 0o644)
	// node-9 is in the controller but has no config peer and no tailnet_ip; nohost is unknown everywhere
	for _, to := range []string{"node-9/x", "nohost/x"} {
		res := rpc(t, s, "tools/call", map[string]any{"name": "fleet_handoff", "arguments": map[string]any{"to": to, "path": src}})
		if res["isError"] != true {
			t.Fatalf("%s must be refused: %v", to, res)
		}
		res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_send_message", "arguments": map[string]any{"to": to, "body": "x"}})
		if res["isError"] != true {
			t.Fatalf("%s send must be refused: %v", to, res)
		}
	}
	ents, err := os.ReadDir(m.HandoffDir)
	if err != nil || len(ents) != 0 {
		t.Fatalf("nothing may be copied for an unroutable host: %v %v", err, ents)
	}
}

func TestNoControllerKeepsStaticOnlyBehavior(t *testing.T) {
	posts := make(chan relay.Inbound, 4)
	m := aliasMesh(t, posts)
	m.Cfg.FCPURL = ""
	s := New("fleet-mesh", "test", m.Tools()...)
	res := rpc(t, s, "tools/call", map[string]any{"name": "fleet_send_message", "arguments": map[string]any{"to": "node-2/alpha", "body": "x"}})
	if res["isError"] != true {
		t.Fatalf("with no controller an hid cannot be resolved: %v", res)
	}
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_send_message", "arguments": map[string]any{"to": "studio-host-2/alpha", "body": "x"}})
	if res["isError"] == true {
		t.Fatalf("a config peers key needs no controller: %v", res)
	}
	<-posts
}

func TestAliasPeerAndControllerHIDResolution(t *testing.T) {
	posts5 := make(chan relay.Inbound, 4)
	posts6 := make(chan relay.Inbound, 4)
	node5 := fakeRelay(t, "studio-host-5", posts5)
	node6 := fakeRelay(t, "studio-host-6", posts6)
	fcp := fakeHosts(t,
		map[string]any{"excluded": false, "hid": "studio-host-5", "registry_name": "studio-host-5", "magicdns": nil, "tailnet_ip": nil, "aliases": []string{"node-5", "workstation-alpha"}},
		map[string]any{"excluded": false, "hid": "studio-host-6", "registry_name": "studio-host-6", "magicdns": nil, "tailnet_ip": "198.51.100.108", "aliases": []string{"workstation-beta"}},
	)
	cfg := relay.Config{
		Host: "studio-host-2", Hid: "node-2", Listen: "198.51.100.69:7420", FCPURL: fcp,
		Peers:      map[string]string{"studio-host-5": node5, "studio-host-6": node6},
		AllowNodes: []string{"studio-host-5", "studio-host-6"},
		ReplyDir:   t.TempDir(),
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := &Mesh{Cfg: cfg, SelfSession: "self-sid", SelfName: "orch", HandoffDir: filepath.Join(t.TempDir(), "handoff")}
	m.SharedHealth = sharedHealthFixture{mesh: m, verdict: "OK"}
	if err := os.MkdirAll(m.HandoffDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 12, 21, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return t0 }
	s := New("fleet-mesh", "test", m.Tools()...)

	res := rpc(t, s, "tools/call", map[string]any{"name": "fleet_list_agents", "arguments": map[string]any{"host": "workstation-alpha"}})
	if res["isError"] == true {
		t.Fatalf("fleet_list_agents(workstation-alpha) failed: %v", res)
	}
	if sc := res["structuredContent"].(map[string]any); len(sc["agents"].([]any)) != 4 {
		t.Fatalf("list(workstation-alpha): %v", sc)
	}

	src := filepath.Join(t.TempDir(), "bundle")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}

	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_handoff", "arguments": map[string]any{"to": "studio-host-5/alpha", "path": src}})
	if res["isError"] == true {
		t.Fatalf("handoff(studio-host-5) failed: %v", res)
	}
	sc := res["structuredContent"].(map[string]any)
	if dest := sc["dest"].(string); !strings.HasPrefix(dest, filepath.Join(m.HandoffDir, "node-5", "20261112T210000Z-studio-host-2-bundle")) {
		t.Fatalf("handoff(studio-host-5) dest = %s, want under node-5", dest)
	}
	<-posts5

	t0 = t0.Add(time.Second)
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_handoff", "arguments": map[string]any{"to": "workstation-alpha/alpha", "path": src}})
	if res["isError"] == true {
		t.Fatalf("handoff(workstation-alpha) failed: %v", res)
	}
	sc = res["structuredContent"].(map[string]any)
	if dest := sc["dest"].(string); !strings.HasPrefix(dest, filepath.Join(m.HandoffDir, "node-5", "20261112T210001Z-studio-host-2-bundle")) {
		t.Fatalf("handoff(workstation-alpha) dest = %s, want under node-5", dest)
	}
	<-posts5

	t0 = t0.Add(time.Second)
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_handoff", "arguments": map[string]any{"to": "studio-host-6/alpha", "path": src}})
	if res["isError"] == true {
		t.Fatalf("handoff(studio-host-6) failed: %v", res)
	}
	sc = res["structuredContent"].(map[string]any)
	if dest := sc["dest"].(string); !strings.HasPrefix(dest, filepath.Join(m.HandoffDir, "node-6", "20261112T210002Z-studio-host-2-bundle")) {
		t.Fatalf("handoff(studio-host-6) dest = %s, want under node-6", dest)
	}
	<-posts6
}

func TestShortHIDCanonicalSixHostMapping(t *testing.T) {
	cases := map[string]string{
		"studio-host":                    "node-1",
		"studio-host-1":                  "node-1",
		"node-1":                         "node-1",
		"studio-host-2":                  "node-2",
		"node-2":                         "node-2",
		"studio-host-3":                  "node-3",
		"node-3":                         "node-3",
		"studio-host-4":                  "node-4",
		"node-4":                         "node-4",
		"studio-host-5":                  "node-5",
		"studio-host-5.example.invalid":  "node-5",
		"node-5":                         "node-5",
		"workstation-alpha":              "node-5",
		"studio-host-6":                  "node-6",
		"STUDIO-HOST-6.example.invalid":  "node-6",
		"node-6":                         "node-6",
		"workstation-beta":               "node-6",
		"studio-host-10":                 "node-10",
		"STUDIO-HOST-10.example.invalid": "node-10",
		"node-10":                        "node-10",
		"fenced-host-1":                  "fenced-host-1",
	}
	for input, want := range cases {
		if got := ShortHID(input); got != want {
			t.Fatalf("ShortHID(%q) = %q, want %q", input, got, want)
		}
	}
}
