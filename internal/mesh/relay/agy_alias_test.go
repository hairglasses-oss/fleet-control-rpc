package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

const (
	aliasThread = "00000000-0000-4000-8000-000000009006"
	aliasOther  = "00000000-0000-4000-8000-000000009081"
)

func aliasSend(f *fix, target string) (Result, int) {
	return f.r.Deliver(context.Background(), target, Inbound{FromHost: "node-1", FromSession: "sender", FromName: "peer", Body: "neutral alias probe " + target})
}

// An enrolled agy row is published under the bare thread UUID; the
// pre-enrollment forms must reach the same durable queue, not 404.
func TestAgyAliasesReachEnrolledRowQueue(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mailbox = testMailbox(t)
	ft := &fakeTmux{idle: true}
	f.r.tmux = ft
	f.r.locals = append(f.r.locals, discover.Local{Session: discover.Session{SessionID: aliasThread, ThreadID: aliasThread, IdentitySource: "native_owner_pid_start", Tool: discover.ToolAgy, PID: 4242, ProcStart: "9999", Name: aliasThread, MailboxEnabled: true, Inbox: discover.InboxNone}})
	for _, target := range []string{aliasThread, "agy:node-2:" + aliasThread, "agy:NODE-2:" + "00000000-0000-4000-8000-000000009006", "agy:node-2:4242:9999"} {
		res, code := aliasSend(f, target)
		if code != 202 || res.Verdict != "ACCEPTED" || res.ToSession != aliasThread {
			t.Fatalf("%s: %d %+v", target, code, res)
		}
	}
	if n := len(f.r.mailbox.page(aliasThread, 0).Messages); n != 4 {
		t.Fatalf("aliases did not share the bare-UUID queue: %d messages", n)
	}
	if len(ft.typed) != 0 {
		t.Fatalf("terminal injection used: %v", ft.typed)
	}
}

// Red controls: an alias never manufactures consent or crosses host, pid or start.
func TestAgyAliasNeverGrantsConsentOrCrossesIdentity(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mailbox = testMailbox(t)
	ft := &fakeTmux{idle: true}
	f.r.tmux = ft
	// Unenrolled rows as discovery publishes them: process-form and presence-form IDs.
	f.r.locals = append(f.r.locals,
		discover.Local{Session: discover.Session{SessionID: "agy:node-2:5151:700", ProcessID: "agy:node-2:5151:700", Tool: discover.ToolAgy, PID: 5151, ProcStart: "700", Name: "agy-5151", Inbox: discover.InboxNone}},
		discover.Local{Session: discover.Session{SessionID: "agy:node-2:" + aliasOther, ThreadID: aliasOther, Tool: discover.ToolAgy, PID: 5252, ProcStart: "800", Name: "agy-ffffffff", Inbox: discover.InboxNone}},
		discover.Local{Session: discover.Session{SessionID: aliasThread, ThreadID: aliasThread, Tool: discover.ToolAgy, PID: 4242, ProcStart: "9999", Name: aliasThread, MailboxEnabled: true, Inbox: discover.InboxNone}},
	)
	for _, tc := range []struct {
		target string
		code   int
		verdic string
	}{
		{"agy:node-2:5151:700", 409, "UNSUPPORTED"},            // unenrolled: no consent, exact row, still refused
		{"agy:node-2:" + aliasOther, 409, "UNSUPPORTED"},       // unenrolled presence row: still refused
		{"agy:node-1:" + aliasThread, 404, "NO_SESSION"},       // other host's address is not ours
		{"agy:node-2:4242:1", 404, "NO_SESSION"},               // wrong proc start (PID reuse)
		{"agy:node-2:4243:9999", 404, "NO_SESSION"},            // wrong pid
		{"agy:node-2:" + aliasOther + ":x", 404, "NO_SESSION"}, // not a pid form
		{"agy:node-2:5151:700:extra", 404, "NO_SESSION"},       // too many fields
	} {
		res, code := aliasSend(f, tc.target)
		if code != tc.code || res.Verdict != tc.verdic {
			t.Fatalf("%s: want %d %s got %d %+v", tc.target, tc.code, tc.verdic, code, res)
		}
	}
	if len(ft.typed) != 0 {
		t.Fatalf("terminal injection used: %v", ft.typed)
	}
}

// Two enrolled rows claiming one thread must not pick one arbitrarily.
func TestAgyAliasDuplicateThreadIsAmbiguous(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mailbox = testMailbox(t)
	row := discover.Local{Session: discover.Session{SessionID: aliasThread, ThreadID: aliasThread, Tool: discover.ToolAgy, PID: 4242, ProcStart: "9999", MailboxEnabled: true, Inbox: discover.InboxNone}}
	dup := row
	dup.PID = 4343
	f.r.locals = append(f.r.locals, row, dup)
	res, code := aliasSend(f, "agy:node-2:"+aliasThread)
	if code != 409 || res.Verdict != "AMBIGUOUS" {
		t.Fatalf("%d %+v", code, res)
	}
}

func TestSwarmWorkerVirtualAddressingLoopbackWakeAndNoAckLoopDedup(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)

	const secretToken = "top-secret-csrf-token-value-12345"
	var wakeHeaderToken string
	var wakeBodyBytes []byte
	var wakeCalls int
	wakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wakeCalls++
		wakeHeaderToken = r.Header.Get("X-Antigravity-Csrf-Token")
		wakeBodyBytes, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer wakeSrv.Close()

	sessionsDir := filepath.Join(tempHome, ".gemini", "antigravity-cli", "runtime", "sessions")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	epDoc := map[string]any{
		"conversation_id": aliasThread,
		"ls_address":      strings.TrimPrefix(wakeSrv.URL, "http://"),
		"pid":             4242,
		"proc_start":      "9999",
		"csrf_token":      secretToken,
	}
	epRaw, _ := json.Marshal(epDoc)
	if err := os.WriteFile(filepath.Join(sessionsDir, aliasThread+".json"), epRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	f := newFix(t, nil, nil)
	f.r.mailbox = testMailbox(t)
	var bridgeCalls []string
	f.r.workerBridge = func(_ context.Context, swarmCID, worker, sender, body string) error {
		bridgeCalls = append(bridgeCalls, swarmCID+"|"+worker+"|"+sender+"|"+body)
		return nil
	}
	f.r.locals = append(f.r.locals, discover.Local{
		Session: discover.Session{
			SessionID:      aliasThread,
			ThreadID:       aliasThread,
			IdentitySource: "native_owner_pid_start",
			Tool:           discover.ToolAgy,
			PID:            4242,
			ProcStart:      "9999",
			Name:           aliasThread,
			MailboxEnabled: true,
			Inbox:          discover.InboxNone,
			Inbound:        discover.InboundHTTP,
			InboundTarget:  wakeSrv.URL,
		},
	})

	in1 := Inbound{FromHost: "node-1", FromSession: "sender", FromName: "peer", Body: "[NO-ACK-LOOP] task slice 1"}
	res1, code1 := f.r.Deliver(context.Background(), aliasThread+":author-fleetmesh", in1)
	if code1 != 202 || res1.Verdict != "ACCEPTED" || res1.ToSession != aliasThread || res1.TargetWorker != "author-fleetmesh" {
		t.Fatalf("virtual worker delivery failed: code=%d res=%+v", code1, res1)
	}
	if wakeCalls != 1 || wakeHeaderToken != secretToken {
		t.Fatalf("expected 1 loopback wake with in-memory csrf header, got calls=%d token=%q", wakeCalls, wakeHeaderToken)
	}
	if strings.Contains(string(wakeBodyBytes), secretToken) {
		t.Fatal("csrf_token leaked in loopback wake request body")
	}
	resJSON, _ := json.Marshal(res1)
	if strings.Contains(string(resJSON), secretToken) {
		t.Fatal("csrf_token leaked in Result JSON")
	}
	if len(bridgeCalls) != 1 || !strings.HasPrefix(bridgeCalls[0], aliasThread+"|author-fleetmesh|node-1/peer|") {
		t.Fatalf("unexpected workerBridge calls: %+v", bridgeCalls)
	}

	resDup, codeDup := f.r.Deliver(context.Background(), "@node-2/"+aliasThread+":author-fleetmesh", in1)
	if codeDup != 200 || resDup.Verdict != "DROPPED_DUPLICATE" {
		t.Fatalf("expected [NO-ACK-LOOP] duplicate to be suppressed with 200 DROPPED_DUPLICATE, got %d %+v", codeDup, resDup)
	}
	if wakeCalls != 1 || len(bridgeCalls) != 1 {
		t.Fatalf("duplicate [NO-ACK-LOOP] triggered extra wake or bridge call: wakes=%d bridge=%d", wakeCalls, len(bridgeCalls))
	}

	in2 := Inbound{FromHost: "node-1", FromSession: "sender", FromName: "peer", Body: "@verifier-1 [NO-ACK-LOOP] review ready"}
	res2, code2 := f.r.Deliver(context.Background(), aliasThread, in2)
	if code2 != 202 || res2.Verdict != "ACCEPTED" || res2.TargetWorker != "verifier-1" {
		t.Fatalf("expected body @verifier-1 prefix extraction, got %d %+v", code2, res2)
	}

	page := f.r.mailbox.page(aliasThread, 0)
	if len(page.Messages) != 2 || page.Messages[0].TargetWorker != "author-fleetmesh" || page.Messages[1].TargetWorker != "verifier-1" {
		t.Fatalf("unexpected parent coordinator mailbox messages: %+v", page.Messages)
	}
	workerPage := f.r.mailbox.page(aliasThread+":author-fleetmesh", 0)
	if len(workerPage.Messages) != 1 || workerPage.Messages[0].TargetWorker != "author-fleetmesh" {
		t.Fatalf("unexpected worker filtered page: %+v", workerPage.Messages)
	}
	journalRaw, err := os.ReadFile(f.r.mailbox.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(journalRaw), secretToken) {
		t.Fatal("csrf_token leaked into durable mailbox journal")
	}

	resHaz, codeHaz := f.r.Deliver(context.Background(), "blocked-cid-0001-1111-4000-8000-000000000001:author-fleetmesh", Inbound{FromHost: "node-1", FromSession: "sender", FromName: "peer", Body: "test"})
	if codeHaz != 403 || resHaz.Verdict != "REFUSED" {
		t.Fatalf("expected banned-CID virtual worker target to be refused 403, got %d %+v", codeHaz, resHaz)
	}
}
