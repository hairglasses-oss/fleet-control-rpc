package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

func TestSendRequiringReply(t *testing.T) {
	const sender = "00000000-0000-4000-8000-000000000001"
	const target = "00000000-0000-4000-8000-000000000002"
	for _, tc := range []struct {
		name      string
		self      string
		ready     int
		echo      string
		wantPosts int32
		wantOK    bool
	}{
		{"qualified", sender, 200, sender, 1, true},
		{"identity-mismatch", target, 200, sender, 0, false},
		{"unregistered", sender, 403, sender, 0, false},
		{"wrong-mailbox", sender, 200, target, 0, false},
		{"older-local-relay", sender, 404, sender, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/mailbox/"+sender+"/ready" || tc.self != sender {
					t.Errorf("unexpected preflight %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.ready)
				fmt.Fprintf(w, `{"ready":true,"session_id":%q}`, tc.echo)
			}))
			defer local.Close()
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				var in relay.Inbound
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
				}
				if r.Method != http.MethodPost || r.URL.Path != "/v1/inbox/"+target+"/require-reply" || in.FromSession != sender || in.MsgID == "" || in.CorrelationID != in.MsgID {
					t.Error("incorrect strict dispatch")
				}
				w.WriteHeader(202)
				json.NewEncoder(w).Encode(relay.Result{Verdict: "ACCEPTED", ReceiverHost: "beta", MsgID: in.MsgID, CorrelationID: in.CorrelationID, ToSession: target})
			}))
			defer remote.Close()
			m := Mesh{Cfg: relay.Config{Host: "alpha", Listen: strings.TrimPrefix(local.URL, "http://"), Peers: map[string]string{"beta": strings.TrimPrefix(remote.URL, "http://")}}, SelfSession: tc.self, replySender: func(string, string) (string, error) { return sender, nil }}
			res := rpc(t, New("mesh", "test", m.Tools()...), "tools/call", map[string]any{"name": "fleet_send_request", "arguments": map[string]string{"to": "beta/" + target, "body": "hello", "from_name": "display"}})
			out, ok := res["structuredContent"].(map[string]any)
			if ok != tc.wantOK || posts.Load() != tc.wantPosts {
				t.Fatalf("got posts=%d response=%v", posts.Load(), res)
			}
			if tc.wantOK && (out["from"] != "alpha/"+sender || out["to"] != "beta/"+target || out["message_id"] == "" || out["message_id"] != out["correlation_id"]) {
				t.Fatal("incomplete routing receipt")
			}
		})
	}
}

func TestSendRequestRequiresOwnershipAndRejectsUnknownArguments(t *testing.T) {
	posts := make(chan relay.Inbound, 4)
	m := newMesh(t, posts)
	lookups := 0
	m.replySender = func(string, string) (string, error) {
		lookups++
		return "", errors.New("shared_thread_identity_unavailable")
	}
	server := New("mesh", "test", m.Tools()...)
	for _, tc := range []struct {
		field   string
		want    string
		lookups int
	}{
		{"require_reply", "unknown field", 0},
		{"", "shared_thread_identity_unavailable", 1},
	} {
		args := map[string]any{"to": "node-2/00000000-0000-4000-8000-000000000002", "body": "request"}
		if tc.field != "" {
			args[tc.field] = false
		}
		res := rpc(t, server, "tools/call", map[string]any{"name": "fleet_send_request", "arguments": args})
		if res["isError"] != true || !strings.Contains(fmt.Sprint(res["content"]), tc.want) || lookups != tc.lookups || len(posts) != 0 {
			t.Fatalf("unexpected dispatch or refusal: %v lookups=%d posts=%d", res, lookups, len(posts))
		}
	}
}

func TestSendRequestUnrecognizedByOlderServer(t *testing.T) {
	m := newMesh(t, make(chan relay.Inbound, 1))
	legacy := New("mesh", "old", Tool{Name: "fleet_send_message", Handler: func(context.Context, json.RawMessage) (any, error) {
		t.Fatal("ordinary message fallback invoked")
		return nil, nil
	}})
	listed := rpc(t, New("mesh", "new", m.Tools()...), "tools/list", map[string]any{})
	found := false
	for _, raw := range listed["tools"].([]any) {
		tool := raw.(map[string]any)
		if tool["name"] == "fleet_send_request" {
			found = true
			schema := tool["inputSchema"].(map[string]any)
			props := schema["properties"].(map[string]any)
			if schema["additionalProperties"] != false || fmt.Sprint(schema["required"]) != "[to body]" || props["to"] == nil || props["body"] == nil || props["from_name"] == nil || len(props) != 3 {
				t.Fatalf("unexpected schema: %v", schema)
			}
		}
	}
	if !found {
		t.Fatal("missing strict tool")
	}
	var out bytes.Buffer
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fleet_send_request","arguments":{"to":"beta/target","body":"request"}}}`
	if err := legacy.Serve(context.Background(), strings.NewReader(req+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Error struct {
			Code    int
			Message string
		}
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Error.Code != -32602 || resp.Error.Message != "unknown tool fleet_send_request" {
		t.Fatalf("unexpected obsolete-server response: %s", out.String())
	}
}
