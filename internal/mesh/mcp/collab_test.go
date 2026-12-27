package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/collab"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

func stubPeer(t *testing.T, sessions []discover.Session) (string, string, *http.ServeMux) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(discover.Report{
			Schema:     discover.Schema,
			Host:       "node-4",
			ObservedAt: time.Now(),
			Sessions:   sessions,
		})
	})
	mux.HandleFunc("/v1/inbox/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(relay.Result{
			Verdict:   "QUEUED",
			MsgID:     "msg-test-1234",
			ToSession: strings.TrimPrefix(r.URL.Path, "/v1/inbox/"),
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	return srv.URL, addr, mux
}

func TestCollabMCPToolsRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	_, stubHostAddr, mux := stubPeer(t, []discover.Session{
		{SessionID: "1111aaaa-1111", Name: "scope-a-coord", Tool: "claude", Status: "active", ProcessID: "100", Inbound: "accept", MailboxEnabled: true, Cwd: "/srv/scope-a"},
		{SessionID: "deadc1d1-bad", Name: "banned", Tool: "agy", Status: "active", ProcessID: "101", Inbound: "accept", MailboxEnabled: true},
		{SessionID: "2222bbbb-2222", Name: "child-p", Tool: "claude", Status: "active", ProcessID: "102", Inbound: "accept"},
	})
	_ = mux

	m := newMesh(t, make(chan relay.Inbound, 4))
	m.Cfg.Peers = map[string]string{"node-4": stubHostAddr}
	loc, _ := time.LoadLocation("America/Los_Angeles")
	m.Now = func() time.Time { return time.Date(2026, 11, 19, 5, 30, 0, 0, loc) }
	psiPath := collab.NewService().PSIPath
	if err := os.MkdirAll(filepath.Dir(psiPath), 0700); err != nil {
		t.Fatal(err)
	}
	stamp := m.Now().Unix()
	psi := fmt.Sprintf(`{"schema":"hg-psi-fleet/v1","ts":%[1]d,"stale_s":30,"hosts":{"node-4":{"fresh":true,"psi_ok":true,"cpu_psi_avg10":0,"mem_psi_avg10":0,"io_psi_avg10":0,"mem_avail_pct":60,"record":{"ts":%[1]d}}}}`, stamp)
	if err := os.WriteFile(psiPath, []byte(psi), 0600); err != nil {
		t.Fatal(err)
	}

	s := New("fleet-mesh", "test", m.Tools()...)

	res := rpc(t, s, "tools/call", map[string]any{
		"name": "fleet_collab_match_peers",
		"arguments": map[string]any{
			"scopes":            []string{"scope-a", "scope-b"},
			"include_overnight": true,
		},
	})
	sc := res["structuredContent"].(map[string]any)
	peers := sc["peers"].([]any)
	if len(peers) != 1 {
		t.Fatalf("expected 1 deduplicated eligible peer, got %+v", sc)
	}
	refused := sc["refused_hazard5"].([]any)
	if len(refused) != 1 {
		t.Fatalf("expected 1 refused banned-CID peer, got %+v", sc)
	}

	binDir := t.TempDir()
	script := filepath.Join(binDir, "hg-tier1")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' '{\"paths\":[\"cmd/scope-a/main.go\"],\"conflicts\":[]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	res = rpc(t, s, "tools/call", map[string]any{
		"name": "fleet_collab_propose_lanes",
		"arguments": map[string]any{
			"lanes": []map[string]any{
				{"id": "lane-1", "repo": "repo-a", "paths": []string{"cmd/scope-a/main.go"}, "target_host": "node-4"},
			},
		},
	})
	sc = res["structuredContent"].(map[string]any)
	if int(sc["clear_count"].(float64)) != 1 {
		t.Fatalf("expected clear_count=1, got %+v", sc)
	}

	res = rpc(t, s, "tools/call", map[string]any{
		"name": "fleet_collab_self_organize",
		"arguments": map[string]any{
			"scopes": []string{"scope-a"},
			"hosts":  []string{"node-4"},
			"apply":  true,
		},
	})
	sc = res["structuredContent"].(map[string]any)
	receipts := sc["receipts"].([]any)
	if len(receipts) != 1 {
		t.Fatalf("expected 1 delivery receipt, got %+v", sc)
	}
	first := receipts[0].(map[string]any)
	msgID := first["msg_id"].(string)

	res = rpc(t, s, "tools/call", map[string]any{
		"name": "fleet_collab_verify_receipts",
		"arguments": map[string]any{
			"msg_ids": []string{msgID},
		},
	})
	sc = res["structuredContent"].(map[string]any)
	if sc["weakest_state"].(string) == "" || int(sc["count"].(float64)) != 1 {
		t.Fatalf("unexpected verify_receipts result: %+v", sc)
	}

	_ = context.Background()
	_ = collab.MatchPeersResult{}
	_ = json.RawMessage{}
}
