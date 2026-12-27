//go:build fleet_mesh_pause_strict_intake

package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/tsauth"
)

func TestPausedReaderPreservesMail(t *testing.T) {
	f := newFix(t, func(_ context.Context, ip string) (tsauth.Identity, error) {
		node := "node-1"
		if ip == "198.51.100.2" {
			node = "node-2"
		}
		return tsauth.Identity{IP: ip, Node: node, Tags: []string{"tag:agent-host"}}, nil
	}, nil)
	store := testMailbox(t)
	f.r.mailbox = store
	target := f.r.locals[0].SessionID
	f.r.locals[0].MailboxEnabled = true
	get := func(path string, out any) int {
		resp, err := http.Get(f.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	var caps struct {
		Route struct {
			Paused bool `json:"intake_paused"`
		} `json:"reply_route"`
	}
	if get("/v1/capabilities", &caps) != 200 || !caps.Route.Paused {
		t.Fatal("missing pause evidence")
	}
	var preflight Result
	if get("/v1/mailbox/"+target+"/ready", &preflight) != 409 || preflight.Reason != strictPauseReason {
		t.Fatal(preflight)
	}
	request := Inbound{FromHost: "node-1", FromSession: "sender", FromName: "peer", Body: "ordinary", MsgID: "one", CorrelationID: "one"}
	addr := strings.TrimPrefix(f.srv.URL, "http://")
	res, code, err := PostInbox(context.Background(), nil, addr, target, request)
	if err != nil || code != 202 || res.Verdict != "ACCEPTED" {
		t.Fatal(res, code, err)
	}
	contents := func() string {
		b, err := os.ReadFile(store.path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	ordinary := contents()
	request.RequireReply = true
	request.MsgID = "two"
	res, code, err = PostInbox(context.Background(), nil, addr, target, request)
	if err != nil || code != 409 || res.Reason != strictPauseReason || contents() != ordinary {
		t.Fatal("strict intake changed ordinary journal", res, code, err)
	}
	select {
	case <-f.got:
		t.Fatal("native fallback")
	default:
	}

	existing, err := store.accept(target, request)
	if err != nil {
		t.Fatal(err)
	}
	strict := contents()
	store.close()
	store, err = openMailbox(store.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { store.close() }()
	f.r.mailbox = store
	if len(store.messages) != 2 || !store.messages[1].RequireReply {
		t.Fatal("strict record lost or downgraded")
	}
	f.r.cfg.DevLoopback = false
	f.r.policy.DevLoopback = false
	requestHTTP := func(method, path, addr string, body any, out any) int {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.RemoteAddr = addr
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.r.Handler().ServeHTTP(response, req)
		if err := json.Unmarshal(response.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
		return response.Code
	}
	path := "/v1/mailbox/" + target
	local := "198.51.100.2:12345"
	var denied Result
	if requestHTTP("GET", path, "198.51.100.1:12345", nil, &denied) != 403 || contents() != strict {
		t.Fatal("foreign host read admitted or changed journal", denied)
	}
	var page MailboxPage
	if requestHTTP("GET", path, local, nil, &page) != 200 || len(page.Messages) != 2 {
		t.Fatal("reopened mailbox unreadable", page)
	}
	message := page.Messages[1]
	if message.MessageID != existing.MessageID || message.Receipt != existing.Receipt || !message.RequireReply ||
		message.AcknowledgedAt != nil || message.SourceObservedAt != nil || contents() != strict {
		t.Fatal("read changed strict intent or implied acknowledgment", message)
	}
	action := MailboxAction{MessageID: message.MessageID, Receipt: message.Receipt, ObservedAt: time.Now().UTC()}
	wrong := action
	wrong.Receipt = "wrong"
	denied = Result{}
	if requestHTTP("POST", path+"/ack", local, wrong, &denied) != 409 || contents() != strict {
		t.Fatal("wrong receipt accepted or changed journal", denied)
	}
	denied = Result{}
	if requestHTTP("POST", path+"/ack", "198.51.100.1:12345", action, &denied) != 403 || contents() != strict {
		t.Fatal("foreign host acknowledgment admitted or changed journal", denied)
	}
	type ackResponse struct {
		Verdict    string    `json:"verdict"`
		MessageID  string    `json:"message_id"`
		ObservedAt time.Time `json:"source_observed_at"`
		ReceivedAt time.Time `json:"received_at"`
		Completion string    `json:"task_completion"`
	}
	var ack ackResponse
	if requestHTTP("POST", path+"/ack", local, action, &ack) != 200 || ack.Verdict != "ACKNOWLEDGED" ||
		ack.MessageID != existing.MessageID || !ack.ObservedAt.Equal(action.ObservedAt) || ack.ReceivedAt.IsZero() || ack.Completion != "unknown" {
		t.Fatal("acknowledgment not independently observed", ack)
	}
	acknowledged := contents()
	if acknowledged == strict {
		t.Fatal("acknowledgment not journaled")
	}
	firstAck := ack
	action.ObservedAt = time.Now().UTC()
	ack = ackResponse{}
	if requestHTTP("POST", path+"/ack", local, action, &ack) != 200 || ack != firstAck || contents() != acknowledged {
		t.Fatal("duplicate acknowledgment changed receipt or journal", ack)
	}
	store.close()
	store, err = openMailbox(store.path)
	if err != nil {
		t.Fatal(err)
	}
	f.r.mailbox = store
	page = MailboxPage{}
	if requestHTTP("GET", path, local, nil, &page) != 200 || len(page.Messages) != 2 {
		t.Fatal("acknowledged mailbox unreadable after replay", page)
	}
	message = page.Messages[1]
	if !message.RequireReply || message.AcknowledgedAt == nil || message.SourceObservedAt == nil ||
		!message.AcknowledgedAt.Equal(firstAck.ReceivedAt) || !message.SourceObservedAt.Equal(firstAck.ObservedAt) ||
		message.ReplyState != "" || contents() != acknowledged {
		t.Fatal("replay lost acknowledgment or changed strict intent", message)
	}
	ack = ackResponse{}
	if requestHTTP("POST", path+"/ack", local, action, &ack) != 200 || ack != firstAck || contents() != acknowledged {
		t.Fatal("replayed acknowledgment was not idempotent", ack)
	}
	action.Body = "answer"
	denied = Result{}
	if requestHTTP("POST", path+"/reply", local, action, &denied) != 409 || denied.Reason != strictPauseReason || contents() != acknowledged {
		t.Fatal("paused HTTP reply changed acknowledged journal", denied)
	}
	select {
	case <-f.peer:
		t.Fatal("paused reply dispatched to peer")
	default:
	}
	held, err := store.act(target, action, true)
	if err == nil || err.Error() != strictPauseReason || held.ReplyState != "" || contents() != acknowledged {
		t.Fatal("paused strict reply consumed or changed intent", held, err)
	}
}
