package relay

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
)

func TestRequiredReplyRoute(t *testing.T) {
	const first = "00000000-0000-4000-8000-000000000001"
	const second = "00000000-0000-4000-8000-000000000002"
	f := newFix(t, nil, nil)
	r := f.r
	r.mailbox = testMailbox(t)
	r.bindingProc.Root = t.TempDir()
	dir := filepath.Join(r.bindingProc.Root, "501")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	start := func(value string) {
		write(filepath.Join(dir, "stat"), []byte("501 (codex) S "+strings.Repeat("0 ", 18)+value))
	}
	start("123")
	write(filepath.Join(dir, "cmdline"), []byte("codex\x00app-server\x00"))
	now := time.Now().UTC()
	r.cfg.ProviderBindings = filepath.Join(t.TempDir(), "bindings.json")
	evidence := discover.ProviderBindings{Schema: "fleet.provider-bindings.v1", Host: r.cfg.Host, Source: "native-session-owner", ObservedAt: now, ExpiresAt: now.Add(5 * time.Minute)}
	for _, id := range []string{first, second} {
		evidence.Bindings = append(evidence.Bindings, discover.ProviderBinding{Provider: discover.ToolCodex, ThreadID: id, PID: 501, ProcStart: "123", MailboxConsent: true})
	}
	save := func() {
		b, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		write(r.cfg.ProviderBindings, b)
	}
	save()
	locals, err := discover.BindNativeOwners(r.cfg.ProviderBindings, r.cfg.Host, r.bindingProc, now, nil)
	if err != nil || len(locals) != 2 {
		t.Fatal(locals, err)
	}
	locals[0].Name = "alias"
	r.locals = locals
	ready := func(target string) bool {
		t.Helper()
		resp, err := http.Get(f.srv.URL + "/v1/mailbox/" + target + "/ready")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return false
		}
		var result map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || len(result) != 2 || result["ready"] != true || result["session_id"] != target {
			t.Fatal(result, err)
		}
		return true
	}
	addr := strings.TrimPrefix(f.srv.URL, "http://")
	send := func(target string) bool {
		t.Helper()
		res, code, err := PostInbox(context.Background(), nil, addr, target, Inbound{RequireReply: true, FromHost: r.cfg.Host, FromSession: first, FromName: "sender", Body: "fixture", MsgID: "one", CorrelationID: "one"})
		if err != nil {
			t.Fatal(err)
		}
		return code == 202 && res.Verdict == "ACCEPTED" && res.ToSession == target && res.MsgID == "one" && res.CorrelationID == "one"
	}
	if strictIntakePaused {
		if ready(first) || ready(second) || send(second) {
			t.Fatal("paused route admitted a bound thread")
		}
		if len(r.mailbox.messages) != 0 {
			t.Fatal("pause wrote to the durable mailbox")
		}
		return
	}
	if ready("alias") || send("alias") || !ready(first) || !ready(second) || !send(second) {
		t.Fatal("two threads and exact target")
	}
	r.cfg.Peers[r.cfg.Host] = addr
	r.peers = NewPeerResolver(r.cfg, r.client)
	page := func(target string) MailboxPage {
		resp, err := http.Get(f.srv.URL + "/v1/mailbox/" + target)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var p MailboxPage
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	received := page(second)
	if len(received.Messages) != 1 || len(page(first).Messages) != 0 || !received.Messages[0].RequireReply {
		t.Fatal("destination isolation")
	}
	action := MailboxAction{MessageID: "one", Receipt: received.Messages[0].Receipt, ObservedAt: time.Now().UTC()}
	for _, op := range []string{"ack", "reply"} {
		if op == "reply" {
			action.Body = "answer"
		}
		data, _ := json.Marshal(action)
		resp, err := http.Post(f.srv.URL+"/v1/mailbox/"+second+"/"+op, "application/json", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s HTTP %d", op, resp.StatusCode)
		}
	}
	replies := page(first)
	if len(replies.Messages) != 1 || replies.Messages[0].FromSession != second || replies.Messages[0].CorrelationID != "one" || replies.Messages[0].Body != "answer" {
		t.Fatal("reply not correlated")
	}
	evidence.Bindings[1].MailboxConsent = false
	save()
	if ready(second) || send(second) || !ready(first) {
		t.Fatal("revoked consent")
	}
	evidence.Bindings[1].MailboxConsent = true
	evidence.ObservedAt = now.Add(-5 * time.Minute)
	evidence.ExpiresAt = now.Add(-time.Second)
	save()
	if ready(first) || send(second) {
		t.Fatal("expired lease")
	}
	evidence.ExpiresAt = now.Add(time.Minute)
	save()
	start("124")
	if ready(first) || send(second) || len(r.mailbox.messages) != 2 {
		t.Fatal("reused pid or unexpected write")
	}
	start("123")
	if !ready(first) {
		t.Fatal("restored valid fixture PID")
	}
	if err := os.Rename(r.mailbox.path, r.mailbox.path+".moved"); err != nil {
		t.Fatal(err)
	}
	if ready(first) || send(second) {
		t.Fatal("mailbox journal missing")
	}
}

func TestRequiredReplyNeverFollowsRedirect(t *testing.T) {
	writes := 0
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/inbox/session/require-reply" {
			http.Redirect(w, req, "/v1/inbox/session", 307)
			return
		}
		writes++
	}))
	defer old.Close()
	_, code, err := PostInbox(context.Background(), nil, strings.TrimPrefix(old.URL, "http://"), "session", Inbound{RequireReply: true})
	if err != nil || code != 307 || writes != 0 {
		t.Fatal(code, err, writes)
	}
}

func TestRequiredReplyJournalReopen(t *testing.T) {
	store := testMailbox(t)
	ordinary := Inbound{MsgID: "ordinary", FromHost: "node-1", FromSession: "sender", FromName: "peer", Body: "request", CorrelationID: "chain"}
	strict := ordinary
	strict.MsgID = "strict"
	strict.RequireReply = true
	for _, req := range []Inbound{ordinary, strict} {
		m, err := store.accept("recipient", req)
		if err != nil {
			t.Fatal(err)
		}
		if !req.RequireReply && m.RequestHash != "e15f31ce13b60e61abdb248a6ae80588d3da96ef4c93abbca0b653cad1d70734" {
			t.Fatal("ordinary journal hash changed", m.RequestHash)
		}
	}
	store.close()
	reopened, err := openMailbox(store.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	for _, req := range []Inbound{ordinary, strict} {
		replay, err := reopened.accept("recipient", req)
		if err != nil || replay.MessageID != req.MsgID || replay.RequireReply != req.RequireReply || replay.CorrelationID != "chain" || replay.FromSession != "sender" {
			t.Fatal("reopened intent mismatch", replay, err)
		}
		req.RequireReply = !req.RequireReply
		if _, err := reopened.accept("recipient", req); err == nil {
			t.Fatal("message ID reused across routing modes", req.MsgID)
		}
	}
	if got := len(reopened.page("recipient", 0).Messages); got != 2 {
		t.Fatal("unexpected stored messages", got)
	}
}
