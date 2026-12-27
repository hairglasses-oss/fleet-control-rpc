package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

func TestMailboxProviderNeutralBoundIdentity(t *testing.T) {
	for _, provider := range []string{"claude", "codex", "agy", "cline"} {
		t.Run(provider, func(t *testing.T) {
			calls := 0
			sid := provider + ":logical-session"
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if !strings.HasPrefix(r.URL.Path, "/v1/mailbox/"+sid) {
					t.Errorf("wrong identity: %s", r.URL.Path)
				}
				if r.Method == http.MethodGet {
					if r.URL.Query().Get("cursor") != "7" {
						t.Error("cursor lost")
					}
					json.NewEncoder(w).Encode(map[string]any{"schema": "fleet.mailbox.v1", "next_cursor": 8, "delivery": "unknown"})
					return
				}
				var a relay.MailboxAction
				if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
					t.Error(err)
				}
				if a.MessageID != "message1" || a.Receipt != "private-receipt" || a.ObservedAt.IsZero() {
					t.Errorf("bad action metadata")
				}
				if strings.HasSuffix(r.URL.Path, "/reply") && a.Body != "reply text" {
					t.Error("reply lost")
				}
				json.NewEncoder(w).Encode(map[string]any{"verdict": "ACKNOWLEDGED"})
			}))
			defer s.Close()
			m := &Mesh{Cfg: relay.Config{Listen: strings.TrimPrefix(s.URL, "http://")}, SelfSession: sid, Now: func() time.Time { return time.Unix(123, 0) }}
			page, err := m.ReadInbox(context.Background(), 7)
			if err != nil || page["delivery"] != "unknown" {
				t.Fatalf("%v %v", page, err)
			}
			if _, err = m.AckMessage(context.Background(), "message1", "private-receipt"); err != nil {
				t.Fatal(err)
			}
			if _, err = m.ReplyMessage(context.Background(), "message1", "private-receipt", "reply text"); err != nil {
				t.Fatal(err)
			}
			if calls != 3 {
				t.Fatalf("unexpected retries: %d", calls)
			}
		})
	}
}

func TestMailboxRefusalNoRetryNoReceiptLeak(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(403)
		w.Write([]byte("private-receipt"))
	}))
	defer s.Close()
	m := &Mesh{Cfg: relay.Config{Listen: strings.TrimPrefix(s.URL, "http://")}, SelfSession: "bound"}
	_, err := m.AckMessage(context.Background(), "id", "private-receipt")
	if err == nil || strings.Contains(err.Error(), "private-receipt") || calls != 1 {
		t.Fatalf("unsafe error/retry: %v calls=%d", err, calls)
	}
	m.SelfSession = "../other"
	if _, err = m.ReadInbox(context.Background(), 0); err == nil || calls != 1 {
		t.Fatal("identity traversal accepted")
	}
	m.SelfSession = "bound"
	for _, tool := range m.mailboxTools() {
		if _, err = tool.Handler(context.Background(), json.RawMessage(`{"session":"other"}`)); err == nil {
			t.Fatalf("%s allowed identity override", tool.Name)
		}
	}
	if calls != 1 {
		t.Fatal("invalid args reached transport")
	}
}

func TestMailboxLazySelfSessionResolutionAndNegativeControls(t *testing.T) {
	resolvedID := "cli:studio-host-6:999"
	resolvedName := "hg"
	resolveCalls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/mailbox/00000000-0000-4000-8000-000000009020":
			json.NewEncoder(w).Encode(map[string]any{"schema": "fleet.mailbox.v1", "next_cursor": 3, "delivery": "unknown"})
		case r.URL.Path == "/v1/inbox/target-1":
			var in relay.Inbound
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			json.NewEncoder(w).Encode(relay.Result{Verdict: "ACCEPTED", FromAs: in.FromHost + "/" + in.FromName, ToSession: in.FromSession})
		default:
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte("secret-receipt"))
		}
	}))
	defer s.Close()
	addr := strings.TrimPrefix(s.URL, "http://")
	m := &Mesh{
		Cfg:         relay.Config{Host: "studio-host-6", Listen: addr, Peers: map[string]string{"studio-host-6": addr}},
		SelfSession: "cli:studio-host-6:999",
		SelfName:    "hg",
		SelfSessionResolver: func() (string, string) {
			resolveCalls++
			return resolvedID, resolvedName
		},
	}
	if _, err := m.ReadInbox(context.Background(), 0); err == nil {
		t.Fatal("expected HTTP 403 while session is still cli fallback")
	}
	if resolveCalls != 1 {
		t.Fatalf("expected 1 resolver call while unresolved, got %d", resolveCalls)
	}
	resolvedID = "00000000-0000-4000-8000-000000009020"
	resolvedName = "agy-27859512"
	page, err := m.ReadInbox(context.Background(), 0)
	if err != nil || page["schema"] != "fleet.mailbox.v1" {
		t.Fatalf("expected lazy resolution to succeed, got %v %v", page, err)
	}
	if resolveCalls != 2 {
		t.Fatalf("expected 2 resolver calls after resolution, got %d", resolveCalls)
	}
	sent, err := m.SendMessage(context.Background(), "studio-host-6/target-1", "ping", "")
	if err != nil {
		t.Fatalf("send failed: %v", err)
	}
	if sent["from"] != "studio-host-6/agy-27859512" {
		t.Fatalf("unexpected sender after lazy resolution: %v", sent["from"])
	}
	if resolveCalls != 2 {
		t.Fatalf("resolved identity must be cached without re-scanning, got %d calls", resolveCalls)
	}
	explicit := &Mesh{
		Cfg:         relay.Config{Host: "studio-host-6", Listen: addr},
		SelfSession: "cli:studio-host-6:explicit",
	}
	if _, err := explicit.ReadInbox(context.Background(), 0); err == nil {
		t.Fatal("explicit cli session without resolver must remain fail-closed")
	}
	emptyCLI := &Mesh{
		Cfg:         relay.Config{Host: "studio-host-6", Listen: addr},
		SelfSession: "",
	}
	if _, err := emptyCLI.ReadInbox(context.Background(), 0); err == nil || !strings.Contains(err.Error(), "exact registered session identity") {
		t.Fatalf("empty session without resolver must fail before network: %v", err)
	}
}
