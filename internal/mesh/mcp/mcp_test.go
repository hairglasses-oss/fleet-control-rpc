package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// fakeRelay answers /v1/sessions and records /v1/inbox posts.
func fakeRelay(t *testing.T, host string, posts chan<- relay.Inbound) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/sessions":
			rep := discover.Report{Schema: discover.Schema, Host: host, ObservedAt: time.Now(), Sessions: []discover.Session{
				{SessionID: "sid-1", Name: "alpha", Tool: "claude", Status: "idle", Inbox: "uds", Inbound: "refuse", InboundSource: "user", InboundReason: "crossSessionInbound=refuse in user settings", Tmux: "NODE-2_claude_x_5:@30.%31"},
				{SessionID: "codex:node-2:1:2", Name: "cx", Tool: "codex", Inbox: "tmux", Inbound: "unknown", InboundReason: discover.ReasonCodexNoInbound, Tmux: "agent-j1@workspace:0.0"},
				{SessionID: "sid-3", Name: "dup", Tool: "claude", Inbox: "uds"},
				{SessionID: "sid-4", Name: "dup", Tool: "claude", Inbox: "none"},
			}}
			_ = json.NewEncoder(w).Encode(rep)
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/v1/inbox/"):
			var in relay.Inbound
			_ = json.NewDecoder(r.Body).Decode(&in)
			posts <- in
			w.WriteHeader(202)
			_ = json.NewEncoder(w).Encode(relay.Result{Verdict: "QUEUED", ToSession: strings.TrimPrefix(r.URL.Path, "/v1/inbox/")})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func newMesh(t *testing.T, posts chan<- relay.Inbound) *Mesh {
	t.Helper()
	node2 := fakeRelay(t, "node-2", posts)
	cfg := relay.Config{Host: "node-1", Listen: "198.51.100.1:7420", Peers: map[string]string{"node-2": node2, "down": "127.0.0.1:1"}, AllowNodes: []string{"node-2"}, ReplyDir: t.TempDir()}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := &Mesh{Cfg: cfg, SelfSession: "self-sid", SelfName: "orch", HandoffDir: filepath.Join(t.TempDir(), "handoff")}
	m.SharedHealth = sharedHealthFixture{mesh: m, verdict: "OK"}
	return m
}

// rpc drives the stdio server with one request and returns the result object.
func rpc(t *testing.T, s *Server, method string, params any) map[string]any {
	t.Helper()
	p, _ := json.Marshal(params)
	req := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": json.RawMessage(p)}
	b, _ := json.Marshal(req)
	var out bytes.Buffer
	if err := s.Serve(context.Background(), bytes.NewReader(append(b, '\n')), &out); err != nil {
		t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("not json: %q", out.String())
	}
	if e, ok := resp["error"]; ok {
		t.Fatalf("%s: rpc error %v", method, e)
	}
	return resp["result"].(map[string]any)
}

func TestInitializeAndList(t *testing.T) {
	m := newMesh(t, make(chan relay.Inbound, 4))
	s := New("fleet-mesh", "test", m.Tools()...)
	res := rpc(t, s, "initialize", map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}})
	if res["protocolVersion"] != "2025-03-26" {
		t.Fatalf("%v", res)
	}
	res = rpc(t, s, "tools/list", map[string]any{})
	tools := res["tools"].([]any)
	if len(tools) != 16 {
		t.Fatalf("%d tools", len(tools))
	}
	names := map[string]bool{}
	for _, tl := range tools {
		tm := tl.(map[string]any)
		names[tm["name"].(string)] = true
		if _, ok := tm["inputSchema"].(map[string]any); !ok {
			t.Errorf("%s: no inputSchema object", tm["name"])
		}
		if _, ok := tm["annotations"].(map[string]any)["readOnlyHint"]; !ok {
			t.Errorf("%s: no readOnlyHint", tm["name"])
		}
	}
	for _, n := range []string{"fleet_list_agents", "fleet_send_message", "fleet_send_request", "fleet_run", "fleet_handoff", "fleet_attach_hint", "fleet_relay_status", "fleet_read_inbox", "fleet_ack_message", "fleet_reply_message", "fleet_messaging_capabilities", "fleet_handoff_verify", "fleet_collab_match_peers", "fleet_collab_propose_lanes", "fleet_collab_self_organize", "fleet_collab_verify_receipts"} {
		if !names[n] {
			t.Errorf("missing %s", n)
		}
	}
	// notifications get no reply; unknown methods get an error
	var out bytes.Buffer
	_ = s.Serve(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"+`{"jsonrpc":"2.0","id":7,"method":"nope"}`+"\n"), &out)
	if lines := strings.Count(out.String(), "\n"); lines != 1 || !strings.Contains(out.String(), "-32601") {
		t.Fatalf("out %q", out.String())
	}
}

func TestListAgentsAndAttach(t *testing.T) {
	m := newMesh(t, make(chan relay.Inbound, 4))
	s := New("fleet-mesh", "test", m.Tools()...)
	res := rpc(t, s, "tools/call", map[string]any{"name": "fleet_list_agents", "arguments": map[string]any{}})
	sc := res["structuredContent"].(map[string]any)
	agents := sc["agents"].([]any)
	if len(agents) != 4 {
		t.Fatalf("agents %v", agents)
	}
	if a := agents[0].(map[string]any); a["address"] != "node-2/sid-1" {
		t.Fatalf("%v", a)
	}
	// The receiver's derived inbound control reaches the caller per row; a
	// row from a relay that predates the field carries no inbound key at all.
	if a := agents[0].(map[string]any); a["inbound"] != "refuse" || a["inbound_source"] != "user" || a["inbound_reason"] != "crossSessionInbound=refuse in user settings" {
		t.Fatalf("inbound not passed through: %v", a)
	}
	if a := agents[1].(map[string]any); a["inbound"] != "unknown" || a["inbound_reason"] != discover.ReasonCodexNoInbound {
		t.Fatalf("codex inbound: %v", a)
	}
	if a := agents[2].(map[string]any); a["inbound"] != nil {
		t.Fatalf("an old relay's row must not invent a value: %v", a)
	}
	if note, _ := sc["note"].(string); !strings.Contains(note, "REFUSED_BY_RECEIVER") {
		t.Fatalf("note does not explain inbound: %q", note)
	}
	hosts := sc["hosts"].([]any)
	var downErr string
	for _, h := range hosts {
		hm := h.(map[string]any)
		if hm["host"] == "down" {
			downErr, _ = hm["error"].(string)
		}
	}
	if downErr == "" {
		t.Fatal("unreachable peer must be reported, not dropped")
	}
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_attach_hint", "arguments": map[string]any{"host": "node-2", "session": "cx"}})
	if got := res["structuredContent"].(map[string]any)["attach"]; got != "ssh -t node-2 tmux -L agent-j1 attach -t workspace" {
		t.Fatalf("attach %q", got)
	}
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_attach_hint", "arguments": map[string]any{"host": "node-2", "session": "alpha"}})
	if got := res["structuredContent"].(map[string]any)["attach"]; got != "ssh -t node-2 tmux attach -t NODE-2_claude_x_5" {
		t.Fatalf("attach %q", got)
	}
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_attach_hint", "arguments": map[string]any{"host": "node-2", "session": "dup"}})
	if res["isError"] != true {
		t.Fatalf("ambiguous name must be an error: %v", res)
	}
}

func TestSendHandoffRun(t *testing.T) {
	posts := make(chan relay.Inbound, 4)
	m := newMesh(t, posts)
	s := New("fleet-mesh", "test", m.Tools()...)
	res := rpc(t, s, "tools/call", map[string]any{"name": "fleet_send_message", "arguments": map[string]any{"to": "node-2/alpha", "body": "hi there"}})
	sc := res["structuredContent"].(map[string]any)
	if sc["result"].(map[string]any)["verdict"] != "QUEUED" {
		t.Fatalf("%v", sc)
	}
	in := <-posts
	if in.FromHost != "node-1" || in.FromSession != "self-sid" || in.FromName != "orch" || in.Body != "hi there" {
		t.Fatalf("%+v", in)
	}
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_send_message", "arguments": map[string]any{"to": "nohost/x", "body": "hi"}})
	if res["isError"] != true {
		t.Fatalf("unknown host must error: %v", res)
	}
	// handoff: UNAVAILABLE without the shared tree, COPIED with it
	src := filepath.Join(t.TempDir(), "bundle")
	_ = os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("aaaa"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("bb"), 0o600)
	_ = os.Symlink("a.txt", filepath.Join(src, "link"))
	m.NoRsyncFallback = true
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_handoff", "arguments": map[string]any{"to": "node-2/alpha", "path": src}})
	if v := res["structuredContent"].(map[string]any)["verdict"]; v != "UNAVAILABLE" {
		t.Fatalf("%v", res)
	}
	m.NoRsyncFallback = false
	_ = os.MkdirAll(m.HandoffDir, 0o755)
	m.Now = func() time.Time { return time.Date(2026, 11, 7, 19, 30, 0, 0, time.UTC) }
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_handoff", "arguments": map[string]any{"to": "node-2/alpha", "path": src, "note": "please review"}})
	sc = res["structuredContent"].(map[string]any)
	if sc["verdict"] != "COPIED" || sc["files"] != float64(2) || sc["bytes"] != float64(6) {
		t.Fatalf("%v", sc)
	}
	dest := sc["dest"].(string)
	if !strings.HasPrefix(dest, filepath.Join(m.HandoffDir, "node-2", "20261107T193000Z-node-1-bundle")) {
		t.Fatalf("dest %s", dest)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "bundle", "sub", "b.txt")); err != nil || string(b) != "bb" {
		t.Fatalf("copy: %v %q", err, b)
	}
	if l, err := os.Readlink(filepath.Join(dest, "bundle", "link")); err != nil || l != "a.txt" {
		t.Fatalf("symlink: %v %q", err, l)
	}
	in = <-posts
	if !strings.Contains(in.Body, dest) || !strings.HasSuffix(in.Body, "please review") {
		t.Fatalf("handoff message %q", in.Body)
	}
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_run", "arguments": map[string]any{"cmd": "make ci", "classes": []string{"cpu.std", "host.alwayson"}}})
	if v := res["structuredContent"].(map[string]any)["verdict"]; v != "UNAVAILABLE" {
		t.Fatalf("%v", res)
	}
}

// fakeFCP answers POST /v1/run per fleet.run.v1 / fleet.placement.v1 and
// records the last body it saw.
func fakeFCP(t *testing.T, got *map[string]any, status int, reply map[string]any) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/run" {
			w.WriteHeader(404)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		*got = body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestRunAgainstFCP(t *testing.T) {
	m := newMesh(t, make(chan relay.Inbound, 1))
	var got map[string]any
	m.Cfg.FCPURL = fakeFCP(t, &got, 200, map[string]any{"schema": "fleet.placement.v1", "placement_id": "01J", "kind": "job", "state": "CANCELLED", "hid": "node-2", "unit": "job-01J.scope", "attach_hint": "tmux -L job-01J attach", "launch": map[string]any{"argv": []string{"bash", "-lc", "make ci"}}})
	s := New("fleet-mesh", "test", m.Tools()...)
	res := rpc(t, s, "tools/call", map[string]any{"name": "fleet_run", "arguments": map[string]any{"cmd": "make ci", "classes": []string{"cpu.std", "host.alwayson", "st.local", "st.home", "gpu.cuda:>=10"}, "duration_estimate": "30m", "budget_usd": 2.5, "env": map[string]string{"TOKEN": "op://fleet/thing/credential"}, "dry_run": true}})
	sc := res["structuredContent"].(map[string]any)
	if sc["verdict"] != "CANCELLED" || sc["http_status"] != float64(200) || sc["attach"] != "ssh -t node-2 tmux -L job-01J attach" {
		t.Fatalf("%v", sc)
	}
	if got["schema"] != "fleet.run.v1" || got["kind"] != "job" || got["holder"] != "node-1/self-sid" || got["dry_run"] != true || got["duration_estimate"] != "30m" || got["budget_usd"] != 2.5 {
		t.Fatalf("body %v", got)
	}
	cmd := got["cmd"].([]any)
	if len(cmd) != 3 || cmd[0] != "bash" || cmd[1] != "-lc" || cmd[2] != "make ci" {
		t.Fatalf("cmd %v", cmd)
	}
	cl := got["classes"].(map[string]any)
	if cl["cpu"] != "std" || cl["host"] != "alwayson" || cl["st"] != "local,home" || cl["gpu"] != "cuda:>=10" {
		t.Fatalf("classes %v", cl)
	}
	// 409: no eligible host; the controller's decision document is returned, never a fake placement
	m.Cfg.FCPURL = fakeFCP(t, &got, 409, map[string]any{"schema": "fleet.placement.v1", "state": "FAILED", "decision": map[string]any{"candidates": []map[string]any{{"hid": "node-1", "eligible": false, "reasons": []string{"receipt verdict MISMATCH exit 1"}}}}})
	s = New("fleet-mesh", "test", m.Tools()...)
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_run", "arguments": map[string]any{"cmd": []string{"true"}, "kind": "agent", "classes": map[string]string{"mem": "l"}}})
	sc = res["structuredContent"].(map[string]any)
	if sc["verdict"] != "REFUSED" || sc["http_status"] != float64(409) || sc["placement"].(map[string]any)["decision"] == nil || got["kind"] != "agent" {
		t.Fatalf("%v", sc)
	}
	// the controller's own words reach the caller in reason, verbatim
	if r, _ := sc["reason"].(string); r != "fcp answered 409 state FAILED (node-1: receipt verdict MISMATCH exit 1)" {
		t.Fatalf("reason = %q", r)
	}
	// argument refusals never reach the controller
	got = nil
	for _, bad := range []map[string]any{
		{"cmd": "x", "classes": []string{"disk.fast"}},
		{"cmd": "x", "classes": []string{"cpu.perf", "cpu.low"}},
		{"cmd": "x", "classes": []string{"lock:repo:"}},
		{"cmd": "x", "classes": []string{"lock:repo:a", "lock:repo:b"}},
		{"cmd": "x", "classes": []string{"lock:repo:a"}, "lock_repo": "b"},
		{"cmd": "x", "forbid": []string{"lock:repo:a"}},
		{"cmd": "x", "artifact_url": "https://s3.example.com/out.log?X-Amz-Signature=secret"},
		{"cmd": "x", "spend_binding": map[string]any{"provider": "codex-1", "account_slot": "codex-acct-02", "session_id": "thr-1"}},
		{"cmd": "x", "kind": "cron"},
		{"cmd": "x", "env": map[string]string{"K": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}},
		{"cmd": []string{}},
	} {
		res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_run", "arguments": bad})
		if res["isError"] != true {
			t.Fatalf("%v should be an argument error: %v", bad, res)
		}
	}
	if got != nil {
		t.Fatal("a refused argument set reached the controller")
	}
	m.Cfg.FCPURL = fakeFCP(t, &got, 201, map[string]any{"schema": "fleet.placement.v1", "placement_id": "01K", "kind": "job", "state": "RUNNING", "hid": "studio-host-2", "unit": "job-01K.scope", "attach_hint": "tmux -L job-01K attach", "attach": "ssh -t node-2 tmux -L job-01K attach"})
	s = New("fleet-mesh", "test", m.Tools()...)
	res = rpc(t, s, "tools/call", map[string]any{
		"name": "fleet_run",
		"arguments": map[string]any{
			"cmd":           "make ci",
			"profile":       "gate",
			"classes":       []string{"cpu.std+", "host.alwayson", "st.local", "lock:repo:example-repo"},
			"forbid":        []string{"net.relay", "cpu.low"},
			"preemptible":   false,
			"artifact_url":  "s3://fleet-artifacts/gates/01K.log",
			"spend_binding": map[string]any{"provider": "codex-1", "account_slot": "codex-acct-01", "session_id": "thr-123"},
			"scope":         []string{"/repo/example-repo/internal/controller"},
			"max_runtime_s": 900,
		},
	})
	if got["max_runtime_s"] != float64(900) {
		t.Fatalf("forwarded max_runtime_s: %v", got["max_runtime_s"])
	}
	sc = res["structuredContent"].(map[string]any)
	if sp, _ := got["scope"].([]any); len(sp) != 1 || sp[0] != "/repo/example-repo/internal/controller" {
		t.Fatalf("forwarded scope: %v", got["scope"])
	}
	if sc["verdict"] != "RUNNING" || sc["attach"] != "ssh -t node-2 tmux -L job-01K attach" {
		t.Fatalf("running placement: %v", sc)
	}
	if got["profile"] != "gate" || got["lock_repo"] != "example-repo" || got["preemptible"] != false || got["artifact_url"] != "s3://fleet-artifacts/gates/01K.log" {
		t.Fatalf("forwarded fields: %v", got)
	}
	fb, _ := got["forbid"].(map[string]any)
	if fb["net"] != "relay" || fb["cpu"] != "low" {
		t.Fatalf("forwarded forbid: %v", got["forbid"])
	}
	sb, _ := got["spend_binding"].(map[string]any)
	if sb["provider"] != "codex-1" || sb["account_slot"] != "codex-acct-01" || sb["session_id"] != "thr-123" {
		t.Fatalf("forwarded spend_binding: %v", got["spend_binding"])
	}
	// unreachable controller is UNKNOWN, not REFUSED
	m.Cfg.FCPURL = "http://127.0.0.1:1"
	s = New("fleet-mesh", "test", m.Tools()...)
	res = rpc(t, s, "tools/call", map[string]any{"name": "fleet_run", "arguments": map[string]any{"cmd": "true"}})
	if v := res["structuredContent"].(map[string]any)["verdict"]; v != "UNKNOWN" {
		t.Fatalf("%v", res)
	}
}

// A session named with spaces sent its raw name and the relay answered 422;
// the sender now posts the safe form, and the session id when none is left.
func TestSendMessageFreeTextSelfName(t *testing.T) {
	posts := make(chan relay.Inbound, 4)
	m := newMesh(t, posts)
	for _, c := range []struct{ self, override, want string }{
		{"orch fleet mesh", "", "orch-fleet-mesh"},
		{"orch", `my "bot"`, "my-bot"},
		{"   ", "", "self-sid"},
	} {
		m.SelfName = c.self
		out, err := m.SendMessage(context.Background(), "node-2/alpha", "hi", c.override)
		if err != nil {
			t.Fatal(err)
		}
		if in := <-posts; in.FromName != c.want || out["from"] != "node-1/"+c.want {
			t.Fatalf("%q/%q: posted %q, out from %v", c.self, c.override, in.FromName, out["from"])
		}
	}
}
