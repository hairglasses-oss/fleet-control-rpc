package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

func TestListSnapshotIdentityAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, host, source, state, want string
		age                             time.Duration
		old, partial, wrongTime         bool
	}{
		{name: "fresh", host: "node-6", source: "local_discovery_cache", state: "success", want: "success"},
		{name: "old relay", host: "node-6", old: true, want: "unknown"},
		{name: "stale", host: "node-6", source: "local_discovery_cache", state: "success", age: time.Hour, want: "stale"},
		{name: "future", host: "node-6", source: "local_discovery_cache", state: "success", age: -time.Hour, want: "unknown"},
		{name: "partial", host: "node-6", source: "local_discovery_cache", state: "success", partial: true, want: "partial"},
		{name: "wrong source", host: "node-6", source: "controller_cache", state: "success", want: "unknown"},
		{name: "mismatched generation", host: "node-6", source: "local_discovery_cache", state: "success", wrongTime: true, want: "unknown"},
		{name: "unknown state", host: "node-6", source: "local_discovery_cache", state: "invented", want: "unknown"},
		{name: "wrong host", host: "node-2", source: "local_discovery_cache", state: "success", want: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/sessions" {
					t.Error("list attempted something other than one sessions GET")
					w.WriteHeader(500)
					return
				}
				gets.Add(1)
				at := time.Now().Add(-tc.age)
				rep := discover.Report{Schema: discover.Schema, Host: tc.host, ObservedAt: at, Sessions: []discover.Session{{SessionID: "exact-id", Name: "node-6-first-session (2)", Tool: "claude", Inbox: "uds", Inbound: "accept"}}}
				if tc.partial {
					rep.Errors = []string{"source unavailable"}
				}
				payload := struct {
					discover.Report
					Discovery *relay.DiscoverySnapshot `json:"discovery,omitempty"`
				}{Report: rep}
				if !tc.old {
					payload.Discovery = &relay.DiscoverySnapshot{Source: tc.source, State: tc.state, ObservedAt: at, StaleAfterS: 45}
					if tc.wrongTime {
						payload.Discovery.ObservedAt = at.Add(-time.Second)
					}
				}
				_ = json.NewEncoder(w).Encode(payload)
			}))
			defer srv.Close()
			m := &Mesh{Cfg: relay.Config{Peers: map[string]string{"node-6": strings.TrimPrefix(srv.URL, "http://")}}}
			out, err := m.ListAgents(context.Background(), "node-6")
			if err != nil || gets.Load() != 1 {
				t.Fatalf("err=%v GETs=%d", err, gets.Load())
			}
			agents := out["agents"].([]Agent)
			hosts := out["hosts"].([]hostsReport)
			if tc.want == "error" {
				if len(agents) != 0 || hosts[0].Error == "" {
					t.Fatalf("wrong-subject listing was advertised: %v", out)
				}
				return
			}
			if len(agents) != 1 || agents[0].Address != "node-6/exact-id" || agents[0].Discovery.State != tc.want || agents[0].Inbound != "accept" || agents[0].MailboxEnabled {
				t.Fatalf("%v", out)
			}
		})
	}
}

func TestListedButUnresolvedIsOneAttemptWithEvidence(t *testing.T) {
	var posts atomic.Int32
	at := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_ = json.NewEncoder(w).Encode(discover.Report{Schema: discover.Schema, Host: "node-6", ObservedAt: at, Sessions: []discover.Session{{SessionID: "exact-id", Tool: "claude", Inbox: "uds", Inbound: "accept"}}})
			return
		}
		posts.Add(1)
		if r.PathValue("target") != "" || r.URL.Path != "/v1/inbox/exact-id" {
			t.Errorf("target path was rewritten: %s", r.URL.Path)
		}
		w.WriteHeader(503)
		_ = json.NewEncoder(w).Encode(relay.Result{Verdict: "UNKNOWN", ReceiverHost: "node-6", Target: "exact-id", Discovery: &relay.DiscoverySnapshot{Source: "local_discovery_cache", State: "partial", ObservedAt: at, StaleAfterS: 45}})
	}))
	defer srv.Close()
	m := &Mesh{Cfg: relay.Config{Host: "node-2", Peers: map[string]string{"node-6": strings.TrimPrefix(srv.URL, "http://")}}, SelfSession: "sender", SelfName: "sender"}
	listed, err := m.ListAgents(context.Background(), "node-6")
	if err != nil {
		t.Fatal(err)
	}
	address := listed["agents"].([]Agent)[0].Address
	out, err := m.SendMessage(context.Background(), address, "one fixture attempt", "")
	if err != nil || posts.Load() != 1 || out["http"] != 503 {
		t.Fatalf("%v %v posts=%d", out, err, posts.Load())
	}
	res := out["result"].(relay.Result)
	if res.Verdict != "UNKNOWN" || res.Target != "exact-id" || res.Discovery == nil || res.ReceiverHost != "node-6" {
		t.Fatalf("%+v", res)
	}
}

func TestListSnapshotSanitizesIssues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := time.Now()
		_ = json.NewEncoder(w).Encode(struct {
			discover.Report
			Discovery relay.DiscoverySnapshot `json:"discovery"`
		}{Report: discover.Report{Schema: discover.Schema, Host: "node-6", ObservedAt: at}, Discovery: relay.DiscoverySnapshot{Source: "local_discovery_cache", State: "success", ObservedAt: at, StaleAfterS: 45, Issues: []relay.ScanIssue{{Provider: "untrusted", Phase: "private data", Code: "arbitrary remote text"}}}})
	}))
	defer srv.Close()
	m := &Mesh{Cfg: relay.Config{Peers: map[string]string{"node-6": strings.TrimPrefix(srv.URL, "http://")}}}
	out, err := m.ListAgents(context.Background(), "node-6")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := out["hosts"].([]hostsReport)[0].Discovery
	if snapshot.State != "partial" || len(snapshot.Issues) != 1 || snapshot.Issues[0].Code != "source_unavailable" || snapshot.Issues[0].Provider != "unknown" || snapshot.Issues[0].Phase != "discovery" {
		t.Fatalf("%+v", snapshot)
	}
}
