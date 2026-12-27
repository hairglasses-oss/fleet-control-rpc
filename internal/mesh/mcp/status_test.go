package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// statusRelay is a stub relay for the status verb.
type statusRelay struct {
	host        string
	rev, mod    string // build_info labels; rev "" serves no build_info line
	noMetrics   bool   // 404 on /metrics, as a build older than the endpoint
	sessionCode int    // /v1/sessions answer; default 200
	lastOK      int64  // publish last-success gauge
	badHealth   bool   // /healthz answers 200 with a body that is not the document
}

func (s statusRelay) serve(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			if s.badHealth {
				fmt.Fprint(w, "<html>captive portal</html>")
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"host": s.host, "sessions": 4, "uptime_s": 90})
		case "/metrics":
			if s.noMetrics {
				w.WriteHeader(404)
				return
			}
			fmt.Fprintf(w, "# HELP fleet_mesh_publish_total x\nfleet_mesh_publish_total{result=\"ok\"} 7\nfleet_mesh_publish_total{result=\"http_error\"} 2\nfleet_mesh_publish_total{result=\"transport_error\"} 1\n")
			fmt.Fprintf(w, "fleet_mesh_publish_last_success_timestamp_seconds %d\n", s.lastOK)
			fmt.Fprint(w, "fleet_mesh_sessions_inbound{inbound=\"accept\"} 3\nfleet_mesh_sessions_inbound{inbound=\"hold\"} 1\nfleet_mesh_sessions_inbound{inbound=\"refuse\"} 0\nfleet_mesh_sessions_inbound{inbound=\"unknown\"} 0\n")
			fmt.Fprint(w, "fleet_mesh_scan_errors 0\nfleet_mesh_uptime_seconds 120\n")
			if s.rev != "" {
				fmt.Fprintf(w, "fleet_mesh_build_info{revision=%q,modified=%q} 1\n", s.rev, s.mod)
			}
		case "/v1/sessions":
			code := s.sessionCode
			if code == 0 {
				code = 200
			}
			w.WriteHeader(code)
			fmt.Fprint(w, "{}")
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

const (
	revA = "123456789abcdef0123456789abcdef012345678"
	revB = "456789abcdef0123456789abcdef0123456789ab"
)

func statusMesh(t *testing.T, peers map[string]string) *Mesh {
	t.Helper()
	cfg := relay.Config{Host: "node-1", Listen: "198.51.100.1:7420", Peers: peers, AllowNodes: []string{"node-2"}, ReplyDir: t.TempDir()}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	return &Mesh{Cfg: cfg, Now: func() time.Time { return now }, Client: &http.Client{Timeout: 2 * time.Second}}
}

func row(t *testing.T, rep RelayStatusReport, host string) RelayRow {
	t.Helper()
	for _, r := range rep.Rows {
		if r.Host == host {
			return r
		}
	}
	t.Fatalf("no row for %s in %+v", host, rep.Rows)
	return RelayRow{}
}

func TestRelayStatusConverged(t *testing.T) {
	m := statusMesh(t, map[string]string{
		"node-1": statusRelay{host: "node-1", rev: revA, mod: "false", lastOK: 1_800_000_000 - 30}.serve(t),
		"node-2": statusRelay{host: "node-2", rev: revA, mod: "false"}.serve(t),
		"node-5": statusRelay{host: "node-5", rev: revA, mod: "false", sessionCode: 403}.serve(t),
	})
	rep := m.RelayStatus(context.Background(), "")
	if rep.Verdict != StatusConverged || rep.Revision != revA {
		t.Fatalf("verdict %s (%s) revision %s", rep.Verdict, rep.Reason, rep.Revision)
	}
	if len(rep.Rows) != 3 {
		t.Fatalf("%d rows", len(rep.Rows))
	}
	r := row(t, rep, "node-1")
	if !r.Reachable || r.Metrics != "ok" || r.Revision != revA || r.Modified != "false" || r.SessionsHTTP != 200 {
		t.Errorf("node-1 row: %+v", r)
	}
	if r.Sessions == nil || *r.Sessions != 4 || r.UptimeS == nil || *r.UptimeS != 120 {
		t.Errorf("node-1 sessions/uptime: %v %v (uptime must come from /metrics when served)", r.Sessions, r.UptimeS)
	}
	if *r.InboundAccept != 3 || *r.InboundHold != 1 || *r.PublishOK != 7 || *r.PublishErrors != 3 {
		t.Errorf("node-1 counters: %+v", r)
	}
	if r.PublishLastOKAge == nil || *r.PublishLastOKAge != 30 || r.PublishNever {
		t.Errorf("node-1 last ok age: %v never=%v", r.PublishLastOKAge, r.PublishNever)
	}
	if r2 := row(t, rep, "node-2"); !r2.PublishNever || r2.PublishLastOKAge != nil {
		t.Errorf("node-2: a 0 last-success gauge must read never, got age %v never=%v", r2.PublishLastOKAge, r2.PublishNever)
	}
	// A 403 on /v1/sessions is this host's admission, not a build difference.
	if r5 := row(t, rep, "node-5"); r5.SessionsHTTP != 403 || !r5.Reachable {
		t.Errorf("node-5 row: %+v", r5)
	}
}

func TestRelayStatusDrift(t *testing.T) {
	// The P1 case: two hosts on a modified build of another commit.
	m := statusMesh(t, map[string]string{
		"node-1": statusRelay{host: "node-1", rev: revB, mod: "true"}.serve(t),
		"node-2": statusRelay{host: "node-2", rev: revB, mod: "true"}.serve(t),
		"node-5": statusRelay{host: "node-5", rev: revA, mod: "false"}.serve(t),
	})
	rep := m.RelayStatus(context.Background(), "")
	if rep.Verdict != StatusDrift {
		t.Fatalf("verdict %s (%s)", rep.Verdict, rep.Reason)
	}
	for _, want := range []string{"node-5 runs 12345678", "node-1 modified=true", "node-2 modified=true"} {
		if !strings.Contains(rep.Reason, want) {
			t.Errorf("reason %q lacks %q", rep.Reason, want)
		}
	}
	// One host on another commit, everything clean: the odd host is named.
	m = statusMesh(t, map[string]string{
		"node-1": statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t),
		"node-2": statusRelay{host: "node-2", rev: revA, mod: "false"}.serve(t),
		"node-5": statusRelay{host: "node-5", rev: revB, mod: "false"}.serve(t),
	})
	rep = m.RelayStatus(context.Background(), "")
	if rep.Verdict != StatusDrift || !strings.Contains(rep.Reason, "node-5 runs 456789ab") || strings.Contains(rep.Reason, "node-1 runs") {
		t.Fatalf("verdict %s reason %q", rep.Verdict, rep.Reason)
	}
	// A two-way tie names both sides.
	m = statusMesh(t, map[string]string{
		"node-1": statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t),
		"node-2": statusRelay{host: "node-2", rev: revB, mod: "false"}.serve(t),
	})
	rep = m.RelayStatus(context.Background(), "")
	if rep.Verdict != StatusDrift || !strings.Contains(rep.Reason, "node-1 runs") || !strings.Contains(rep.Reason, "node-2 runs") {
		t.Fatalf("tie: verdict %s reason %q", rep.Verdict, rep.Reason)
	}
	// Same commit, one dirty build: still drift.
	m = statusMesh(t, map[string]string{
		"node-1": statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t),
		"node-2": statusRelay{host: "node-2", rev: revA, mod: "true"}.serve(t),
	})
	rep = m.RelayStatus(context.Background(), "")
	if rep.Verdict != StatusDrift || !strings.Contains(rep.Reason, "node-2 modified=true") {
		t.Fatalf("dirty: verdict %s reason %q", rep.Verdict, rep.Reason)
	}
}

func TestRelayStatusUnknown(t *testing.T) {
	good := statusRelay{host: "node-1", rev: revA, mod: "false"}
	for name, tc := range map[string]struct {
		peer string
		want string
		chk  func(RelayRow) bool
	}{
		"old binary":     {statusRelay{host: "node-2", noMetrics: true}.serve(t), "node-2 serves no /metrics", func(r RelayRow) bool { return r.Reachable && r.Metrics == "absent" && r.Revision == "" }},
		"unreachable":    {"127.0.0.1:1", "node-2 unreachable", func(r RelayRow) bool { return !r.Reachable && r.SessionsHTTP == 0 && len(r.Errors) > 0 }},
		"no build info":  {statusRelay{host: "node-2"}.serve(t), "node-2 reports no revision", func(r RelayRow) bool { return r.Reachable && r.Metrics == "ok" }},
		"vcs unknown":    {statusRelay{host: "node-2", rev: "unknown", mod: "unknown"}.serve(t), "node-2 reports no revision", func(r RelayRow) bool { return r.Revision == "unknown" }},
		"modified blank": {statusRelay{host: "node-2", rev: revA, mod: "unknown"}.serve(t), "node-2 modified is not known", func(r RelayRow) bool { return r.Modified == "unknown" }},
		"not a relay":    {statusRelay{host: "node-2", rev: revA, mod: "false", badHealth: true}.serve(t), "node-2 unreachable", func(r RelayRow) bool { return !r.Reachable }},
		"hostile label":  {statusRelay{host: "node-2", rev: "x y<script>", mod: "false"}.serve(t), "node-2 reports no revision", func(r RelayRow) bool { return r.Revision == "" }},
	} {
		t.Run(name, func(t *testing.T) {
			m := statusMesh(t, map[string]string{"node-1": good.serve(t), "node-2": tc.peer})
			rep := m.RelayStatus(context.Background(), "")
			if rep.Verdict != StatusUnknown || !strings.Contains(rep.Reason, tc.want) {
				t.Fatalf("verdict %s reason %q, want UNKNOWN with %q", rep.Verdict, rep.Reason, tc.want)
			}
			if r := row(t, rep, "node-2"); !tc.chk(r) {
				t.Errorf("node-2 row: %+v", r)
			}
		})
	}
	// Drift is a proven difference: it is reported even when another host is unread.
	m := statusMesh(t, map[string]string{
		"node-1": good.serve(t),
		"node-2": statusRelay{host: "node-2", rev: revB, mod: "false"}.serve(t),
		"node-5": "127.0.0.1:1",
	})
	rep := m.RelayStatus(context.Background(), "")
	if rep.Verdict != StatusDrift || !strings.Contains(rep.Reason, "not read: node-5 unreachable") {
		t.Fatalf("verdict %s reason %q", rep.Verdict, rep.Reason)
	}
}

func TestRelayStatusTargets(t *testing.T) {
	// This host is probed at its listen address when peers does not name it.
	m := statusMesh(t, map[string]string{"node-2": statusRelay{host: "node-2", rev: revA, mod: "false"}.serve(t)})
	m.Cfg.Listen = statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t)
	rep := m.RelayStatus(context.Background(), "")
	if rep.Verdict != StatusConverged || len(rep.Rows) != 2 || rep.Rows[0].Host != "node-1" || rep.Rows[0].Addr != m.Cfg.Listen {
		t.Fatalf("verdict %s rows %+v", rep.Verdict, rep.Rows)
	}
	// --host narrows to one row; an unknown name is an error row, never a guess.
	rep = m.RelayStatus(context.Background(), "node-2")
	if rep.Verdict != StatusConverged || len(rep.Rows) != 1 || rep.Rows[0].Host != "node-2" {
		t.Fatalf("one host: verdict %s rows %+v", rep.Verdict, rep.Rows)
	}
	rep = m.RelayStatus(context.Background(), "nope")
	if rep.Verdict != StatusUnknown || len(rep.Rows) != 1 || len(rep.Rows[0].Errors) == 0 || rep.Rows[0].Addr != "" {
		t.Fatalf("unknown name: verdict %s rows %+v", rep.Verdict, rep.Rows)
	}
	// The wrong relay behind an address is visible in the row.
	m = statusMesh(t, map[string]string{"node-1": statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t), "node-2": statusRelay{host: "node-9", rev: revA, mod: "false"}.serve(t)})
	rep = m.RelayStatus(context.Background(), "")
	if r := row(t, rep, "node-2"); r.ReportedHost != "node-9" {
		t.Errorf("reported host %q", r.ReportedHost)
	}
	// An excluded host is skipped without a request and does not decide the verdict.
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	t.Cleanup(srv.Close)
	m = statusMesh(t, map[string]string{"node-1": statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t), "restricted-org-laptop": strings.TrimPrefix(srv.URL, "http://")})
	rep = m.RelayStatus(context.Background(), "")
	if r := row(t, rep, "restricted-org-laptop"); r.Skipped == "" || r.Addr != "" || hits != 0 {
		t.Errorf("excluded host: row %+v hits %d", r, hits)
	}
	if rep.Verdict != StatusConverged {
		t.Errorf("verdict %s (%s): a skipped host must not decide it", rep.Verdict, rep.Reason)
	}
}

func TestRelayStatusTool(t *testing.T) {
	m := statusMesh(t, map[string]string{
		"node-1": statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t),
		"node-2": statusRelay{host: "node-2", rev: revB, mod: "false"}.serve(t),
	})
	s := New("fleet-mesh", "test", m.Tools()...)
	res := rpc(t, s, "tools/call", map[string]any{"name": "fleet_relay_status", "arguments": map[string]any{}})
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	var rep RelayStatusReport
	if err := json.Unmarshal([]byte(text), &rep); err != nil {
		t.Fatalf("not a report: %q", text)
	}
	if rep.Verdict != StatusDrift || len(rep.Rows) != 2 || rep.From != "node-1" {
		t.Fatalf("report %+v", rep)
	}
}

func TestRelayStatusFencesAssociateAndExcludedHostsZeroHTTPDials(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	t.Cleanup(srv.Close)
	trapAddr := strings.TrimPrefix(srv.URL, "http://")
	m := statusMesh(t, map[string]string{
		"node-1":             statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t),
		"owner-wsl-2":        statusRelay{host: "owner-wsl-2", rev: revA, mod: "false"}.serve(t),
		"owner-wsl-1":        statusRelay{host: "owner-wsl-1", rev: revA, mod: "false"}.serve(t),
		"owner-wsl-3":        statusRelay{host: "owner-wsl-3", rev: revA, mod: "false"}.serve(t),
		"fenced-host-box":    trapAddr,
		"home-pc":            trapAddr,
		"finance-pc-1":       trapAddr,
		"restricted-org-box": trapAddr,
	})
	rep := m.RelayStatus(context.Background(), "")
	if rep.Verdict != StatusConverged || hits != 0 {
		t.Fatalf("expected CONVERGED with 0 dials to fenced hosts, got verdict=%s reason=%q hits=%d", rep.Verdict, rep.Reason, hits)
	}
	for _, owner := range []string{"node-1", "owner-wsl-2", "owner-wsl-1", "owner-wsl-3"} {
		if r := row(t, rep, owner); r.Skipped != "" || r.Addr == "" {
			t.Fatalf("expected first-party host %s to be probed live, got %+v", owner, r)
		}
	}
	for _, fenced := range []string{"fenced-host-box", "home-pc", "finance-pc-1", "restricted-org-box"} {
		if r := row(t, rep, fenced); r.Skipped == "" || r.Addr != "" {
			t.Fatalf("expected fenced host %s to be skipped with empty addr, got %+v", fenced, r)
		}
		single := m.RelayStatus(context.Background(), fenced)
		if len(single.Rows) != 1 || single.Rows[0].Skipped == "" || single.Rows[0].Addr != "" || hits != 0 {
			t.Fatalf("expected single RelayStatus(%s) to skip with 0 dials, got %+v hits=%d", fenced, single, hits)
		}
	}
}
