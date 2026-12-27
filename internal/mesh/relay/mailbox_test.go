package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

func testMailbox(t *testing.T) *mailboxStore {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	s, e := openMailbox(filepath.Join(dir, "mail.jsonl"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(s.close)
	return s
}

func TestMailboxDurabilityCorrelationAndAck(t *testing.T) {
	s := testMailbox(t)
	in := Inbound{MsgID: "one", FromHost: "node-1", FromSession: "sender", FromName: "peer", Body: "request", CorrelationID: "prior"}
	m, e := s.accept("target", in)
	if e != nil {
		t.Fatal(e)
	}
	dup, e := s.accept("target", in)
	if e != nil || dup.Sequence != m.Sequence || len(s.messages) != 1 {
		t.Fatal("idempotent acceptance failed", e)
	}
	in.Body = "different"
	if _, e = s.accept("target", in); e == nil {
		t.Fatal("id reuse accepted")
	}
	p := s.page("target", 0)
	if len(p.Messages) != 1 || p.Messages[0].CorrelationID != "prior" || p.Messages[0].AcknowledgedAt != nil {
		t.Fatal("read implied ack", p)
	}
	if len(s.page("other", 0).Messages) != 0 {
		t.Fatal("cross destination leak")
	}
	a := MailboxAction{MessageID: m.MessageID, Receipt: m.Receipt, ObservedAt: time.Now().UTC()}
	wrong := a
	wrong.Receipt = "wrong"
	if _, e = s.act("target", wrong, false); e == nil {
		t.Fatal("wrong receipt accepted")
	}
	future := a
	future.ObservedAt = time.Now().Add(time.Hour)
	if _, e = s.act("target", future, false); e == nil {
		t.Fatal("future observation accepted")
	}
	ack, e := s.act("target", a, false)
	if e != nil || ack.AcknowledgedAt == nil || !ack.SourceObservedAt.Equal(a.ObservedAt) {
		t.Fatal("missing independent times", e)
	}
	s.close()
	loaded, e := openMailbox(s.path)
	if e != nil || len(loaded.messages) != 1 || loaded.messages[0].AcknowledgedAt == nil {
		t.Fatal("restart lost receipt", e)
	}
	if _, e = loaded.act("target", a, true); e != nil {
		t.Fatal(e)
	}
	loaded.close()
	loaded, e = openMailbox(s.path)
	if e != nil {
		t.Fatal(e)
	}
	defer loaded.close()
	if loaded.messages[0].ReplyMessageID == "" || loaded.messages[0].ReplySHA256 == "" {
		t.Fatal("reply identity absent")
	}
	if _, e = loaded.act("target", a, true); e == nil {
		t.Fatal("ambiguous reply retried after restart")
	}
}

func TestMailboxCorruptPartialAndSymlinkRefused(t *testing.T) {
	for _, data := range []string{"{", "{}\n"} {
		s := testMailbox(t)
		if e := os.WriteFile(s.path, []byte(data), 0o600); e != nil {
			t.Fatal(e)
		}
		s.close()
		if _, e := openMailbox(s.path); e == nil {
			t.Fatal("corrupt journal accepted")
		}
	}
	s := testMailbox(t)
	alias := filepath.Join(filepath.Dir(s.path), "alias")
	if e := os.Symlink(s.path, alias); e != nil {
		t.Fatal(e)
	}
	if _, e := openMailbox(alias); e == nil {
		t.Fatal("symlink accepted")
	}
}

func TestMailboxCursorAndExplicitCapacity(t *testing.T) {
	s := testMailbox(t)
	for i := 0; i < 101; i++ {
		if _, e := s.accept("target", Inbound{Body: "message"}); e != nil {
			t.Fatal(e)
		}
	}
	p := s.page("target", 0)
	if len(p.Messages) != 100 || !p.More || p.NextCursor != 100 {
		t.Fatal(p)
	}
	p = s.page("target", p.NextCursor)
	if len(p.Messages) != 1 || p.More {
		t.Fatal(p)
	}
	s.messages = make([]MailboxMessage, 4096)
	if _, e := s.accept("target", Inbound{Body: "overflow"}); e == nil {
		t.Fatal("capacity silently dropped")
	}
}

func TestFourProvidersDurableNoNativeWake(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mailbox = testMailbox(t)
	for _, provider := range []string{"claude", "codex", "agy", "cline"} {
		sid := provider + "-registered"
		f.r.locals = append(f.r.locals, discover.Local{Session: discover.Session{SessionID: sid, Tool: provider, MailboxEnabled: true, Inbox: discover.InboxNone}})
		result, code := f.r.Deliver(context.Background(), sid, Inbound{FromHost: "node-1", FromSession: "sender", FromName: "peer", Body: "neutral request"})
		if code != 202 || result.Verdict != "ACCEPTED" || result.Delivery != "unknown" || result.Reply != "not_observed" {
			t.Fatalf("%s: %d %+v", provider, code, result)
		}
		raw, _ := json.Marshal(result)
		if strings.Contains(string(raw), "receipt") {
			t.Fatal("receiver token leaked to sender")
		}
	}
}

func TestMailboxConcurrentOwnerAndChangedFileRefused(t *testing.T) {
	s := testMailbox(t)
	if other, e := openMailbox(s.path); e == nil {
		other.close()
		t.Fatal("second writer admitted")
	}
	for _, kind := range []string{"replace", "truncate", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			s := testMailbox(t)
			if _, e := s.accept("target", Inbound{Body: "first"}); e != nil {
				t.Fatal(e)
			}
			switch kind {
			case "truncate":
				os.Truncate(s.path, 0)
			case "replace":
				os.Rename(s.path, s.path+".old")
				os.WriteFile(s.path, []byte{}, 0o600)
			case "symlink":
				os.Rename(s.path, s.path+".old")
				os.Symlink(s.path+".old", s.path)
			}
			if _, e := s.accept("target", Inbound{Body: "second"}); e == nil {
				t.Fatal("changed journal accepted")
			}
		})
	}
}

func TestMailboxReplayCannotRewriteAcceptedIntent(t *testing.T) {
	s := testMailbox(t)
	m, e := s.accept("target", Inbound{MsgID: "one", Body: "original"})
	if e != nil {
		t.Fatal(e)
	}
	a := MailboxAction{MessageID: m.MessageID, Receipt: m.Receipt, ObservedAt: time.Now()}
	ack, e := s.act("target", a, false)
	if e != nil {
		t.Fatal(e)
	}
	s.close()
	data, e := os.ReadFile(s.path)
	if e != nil {
		t.Fatal(e)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	ack.Body = "altered"
	ack.RequestHash = intentHash(ack)
	bad, _ := json.Marshal(mailboxEvent{Kind: "acknowledged", Message: ack})
	os.WriteFile(s.path, []byte(lines[0]+"\n"+string(bad)+"\n"), 0o600)
	if reopened, e := openMailbox(s.path); e == nil {
		reopened.close()
		t.Fatal("modified accepted obligation replayed")
	}
}

func TestMailboxReplayAcceptsReplyWrittenBeforeRequestDigest(t *testing.T) {
	s := testMailbox(t)
	m, e := s.accept("target", Inbound{MsgID: "one", Body: "brief"})
	if e != nil {
		t.Fatal(e)
	}
	a := MailboxAction{MessageID: m.MessageID, Receipt: m.Receipt, ObservedAt: time.Now().UTC(), Body: "done"}
	if _, e = s.act("target", a, true); e != nil {
		t.Fatal(e)
	}
	s.close()
	data, e := os.ReadFile(s.path)
	if e != nil {
		t.Fatal(e)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var accepted, legacy mailboxEvent
	if e = json.Unmarshal([]byte(lines[0]), &accepted); e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal([]byte(lines[1]), &legacy); e != nil {
		t.Fatal(e)
	}
	legacy.Message.ReplyRequestSHA256 = ""
	old, _ := json.Marshal(legacy)
	os.WriteFile(s.path, []byte(lines[0]+"\n"+string(old)+"\n"), 0o600)
	reopened, e := openMailbox(s.path)
	if e != nil {
		t.Fatalf("pre-digest reply journal refused on replay: %v", e)
	}
	rows := reopened.page("target", 0).Messages
	reopened.close()
	if len(rows) != 1 || rows[0].ReplyState != "attempted_delivery_unknown" {
		t.Fatalf("legacy reply not restored: %+v", rows)
	}
	live := &mailboxStore{noAckSeen: make(map[string]time.Time)}
	if e = live.apply(accepted, false); e != nil {
		t.Fatal(e)
	}
	if e = live.apply(legacy, false); e == nil {
		t.Fatal("live reply without request digest accepted")
	}
	wrong := legacy
	wrong.Message.ReplyRequestSHA256 = strings.Repeat("0", 64)
	if e = live.apply(wrong, true); e == nil {
		t.Fatal("replay accepted a reply bound to another request digest")
	}
	if e = live.apply(wrong, false); e == nil {
		t.Fatal("live reply bound to another request digest accepted")
	}
}

func TestMailboxAppendRefusesBeforeWriting(t *testing.T) {
	s := testMailbox(t)
	m, e := s.accept("target", Inbound{MsgID: "one", Body: "brief"})
	if e != nil {
		t.Fatal(e)
	}
	before, e := os.ReadFile(s.path)
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now().UTC()
	bad := m
	bad.ReplyState = "attempted_delivery_unknown"
	bad.ReplyMessageID = "reply-one"
	bad.ReplySHA256 = strings.Repeat("a", 64)
	bad.ReplyObservedAt = &now
	if e = s.append(mailboxEvent{Kind: "reply_attempted", Message: bad}); e == nil {
		t.Fatal("live reply without request digest appended")
	}
	after, e := os.ReadFile(s.path)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("refused row reached the journal")
	}
	if rows := s.page("target", 0).Messages; len(rows) != 1 || rows[0].ReplyState != "" {
		t.Fatal("refused row changed in-memory state")
	}
	a := MailboxAction{MessageID: m.MessageID, Receipt: m.Receipt, ObservedAt: now, Body: "done"}
	if _, e = s.act("target", a, true); e != nil {
		t.Fatalf("refused append poisoned the store: %v", e)
	}
	s.close()
	reopened, e := openMailbox(s.path)
	if e != nil {
		t.Fatal(e)
	}
	rows := reopened.page("target", 0).Messages
	reopened.close()
	if len(rows) != 1 || rows[0].ReplyRequestSHA256 != m.RequestHash {
		t.Fatalf("accepted reply not journaled with its digest: %+v", rows)
	}
}

func TestMailboxRefusedAppendLeavesAcknowledgedMessageIntact(t *testing.T) {
	s := testMailbox(t)
	m, e := s.accept("target", Inbound{MsgID: "one", Body: "brief"})
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now().UTC()
	if _, e = s.act("target", MailboxAction{MessageID: m.MessageID, Receipt: m.Receipt, ObservedAt: now}, false); e != nil {
		t.Fatal(e)
	}
	before := s.page("target", 0).Messages
	if len(before) != 1 || before[0].AcknowledgedAt == nil || before[0].SourceObservedAt == nil {
		t.Fatalf("acknowledgment not recorded: %+v", before)
	}
	ackAt, observedAt := *before[0].AcknowledgedAt, *before[0].SourceObservedAt
	bad := before[0]
	bad.ReplyState = "attempted_delivery_unknown"
	bad.ReplyMessageID = "reply-one"
	bad.ReplySHA256 = strings.Repeat("a", 64)
	bad.ReplyObservedAt = &now
	if e = s.append(mailboxEvent{Kind: "reply_attempted", Message: bad}); e == nil {
		t.Fatal("live reply without request digest appended")
	}
	after := s.page("target", 0).Messages
	if len(after) != 1 || after[0].AcknowledgedAt == nil || after[0].SourceObservedAt == nil {
		t.Fatalf("refused append dropped the acknowledgment: %+v", after)
	}
	if !after[0].AcknowledgedAt.Equal(ackAt) || !after[0].SourceObservedAt.Equal(observedAt) {
		t.Fatal("refused append changed acknowledgment times through the shadow copy")
	}
	if after[0].ReplyState != "" || after[0].ReplyMessageID != "" || after[0].ReplyObservedAt != nil {
		t.Fatal("refused append changed reply state")
	}
}

func mailboxSnapshot(t *testing.T, s *mailboxStore) ([]byte, []byte) {
	t.Helper()
	rows, e := json.Marshal(s.page("target", 0).Messages)
	if e != nil {
		t.Fatal(e)
	}
	journal, e := os.ReadFile(s.path)
	if e != nil {
		t.Fatal(e)
	}
	return rows, journal
}

func TestMailboxRefusedAppendsLeaveRowAndJournalIntact(t *testing.T) {
	cases := []struct {
		name    string
		reply   bool
		kind    string
		wantErr string
		edit    func(*MailboxMessage, time.Time)
	}{
		{"immutable change on acknowledged message", false, "acknowledged", "mailbox immutable intent changed", func(m *MailboxMessage, _ time.Time) {
			m.Body = "altered brief"
			m.RequestHash = intentHash(*m)
		}},
		{"immutable change on replied message", true, "acknowledged", "mailbox immutable intent changed", func(m *MailboxMessage, _ time.Time) {
			m.Body = "altered brief"
			m.RequestHash = intentHash(*m)
		}},
		{"second ack on acknowledged message", false, "acknowledged", "invalid acknowledgment transition", func(*MailboxMessage, time.Time) {}},
		{"second reply on replied message", true, "reply_attempted", "invalid reply transition", func(m *MailboxMessage, at time.Time) {
			m.ReplyMessageID = "reply-two"
			m.ReplySHA256 = strings.Repeat("b", 64)
			m.ReplyObservedAt = &at
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := testMailbox(t)
			m, e := s.accept("target", Inbound{MsgID: "one", Body: "brief"})
			if e != nil {
				t.Fatal(e)
			}
			now := time.Now().UTC()
			a := MailboxAction{MessageID: m.MessageID, Receipt: m.Receipt, ObservedAt: now, Body: "done"}
			if _, e = s.act("target", a, false); e != nil {
				t.Fatal(e)
			}
			if c.reply {
				if _, e = s.act("target", a, true); e != nil {
					t.Fatal(e)
				}
			}
			rows := s.page("target", 0).Messages
			if len(rows) != 1 || rows[0].AcknowledgedAt == nil || (c.reply && rows[0].ReplyObservedAt == nil) {
				t.Fatalf("setup state not recorded: %+v", rows)
			}
			beforeRows, beforeJournal := mailboxSnapshot(t, s)
			bad := rows[0]
			c.edit(&bad, now.Add(time.Minute))
			if e = s.append(mailboxEvent{Kind: c.kind, Message: bad}); e == nil {
				t.Fatal("invalid transition appended")
			} else if e.Error() != c.wantErr {
				t.Fatalf("refused for %q, want %q", e.Error(), c.wantErr)
			}
			afterRows, afterJournal := mailboxSnapshot(t, s)
			if !bytes.Equal(beforeJournal, afterJournal) {
				t.Fatalf("refused append reached the journal: %d -> %d bytes", len(beforeJournal), len(afterJournal))
			}
			if !bytes.Equal(beforeRows, afterRows) {
				t.Fatalf("refused append changed the live row:\nbefore %s\nafter  %s", beforeRows, afterRows)
			}
		})
	}
}

func TestRevisedWorkerBriefKeepsReplyIdentity(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.mailbox = testMailbox(t)
	f.r.locals = append(f.r.locals, discover.Local{Session: discover.Session{SessionID: aliasThread, ThreadID: aliasThread, Tool: discover.ToolAgy, MailboxEnabled: true}})
	worker := "reviewer"
	target := aliasThread + ":" + worker
	brief := Inbound{FromHost: "node-1", FromSession: "coordinator", CorrelationID: "task-67", Body: "first brief", MsgID: "brief-1"}
	first, _, err := f.r.mailbox.acceptWithWorker(aliasThread, worker, brief)
	if err != nil {
		t.Fatal(err)
	}
	brief.MsgID, brief.Body = "brief-2", "revised brief"
	revised, _, err := f.r.mailbox.acceptWithWorker(aliasThread, worker, brief)
	if err != nil {
		t.Fatal(err)
	}
	if first.RequestHash == revised.RequestHash {
		t.Fatal("revised brief retained old digest")
	}
	action := func(kind string, message MailboxMessage) map[string]any {
		t.Helper()
		a := MailboxAction{MessageID: message.MessageID, Receipt: message.Receipt, ObservedAt: time.Now().UTC()}
		if kind == "reply" {
			a.Body = "review returned"
		}
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.Post(f.srv.URL+"/v1/mailbox/"+target+"/"+kind, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var result map[string]any
		if err = json.NewDecoder(res.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			t.Fatalf("%s returned %d: %v", kind, res.StatusCode, result)
		}
		return result
	}
	ack := action("ack", first)
	if ack["message_id"] != first.MessageID || ack["task_completion"] != "unknown" {
		t.Fatal(ack)
	}
	rows := f.r.mailbox.page(target, 0).Messages
	if len(rows) != 2 || rows[0].AcknowledgedAt == nil || rows[1].AcknowledgedAt != nil {
		t.Fatal("old acknowledgment affected revised brief")
	}
	action("reply", revised)
	var reply Inbound
	select {
	case reply = <-f.peer:
	case <-time.After(time.Second):
		t.Fatal("reply not observed at fixture peer")
	}
	if reply.FromHost != "node-2" || reply.FromSession != target || reply.CorrelationID != revised.MessageID {
		t.Fatalf("wrong reply attribution: host=%q session=%q correlation=%q", reply.FromHost, reply.FromSession, reply.CorrelationID)
	}
}

func TestMailboxTerminalReplyBindsDigestRecipientAndSource(t *testing.T) {
	s := testMailbox(t)
	first, e := s.accept("target", Inbound{MsgID: "brief-1", FromHost: "node-1", FromSession: "coordinator", CorrelationID: "task-67", Body: "first brief"})
	if e != nil {
		t.Fatal(e)
	}
	revised, e := s.accept("target", Inbound{MsgID: "brief-2", FromHost: "node-1", FromSession: "coordinator", CorrelationID: "task-67", Body: "revised brief"})
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now().UTC()
	stale := MailboxAction{MessageID: revised.MessageID, Receipt: first.Receipt, ObservedAt: now, RequestSHA256: first.RequestHash}
	if _, e = s.act("target", stale, false); e == nil {
		t.Fatal("old receipt closed revised brief")
	}
	staleDigest := MailboxAction{MessageID: revised.MessageID, Receipt: revised.Receipt, ObservedAt: now, RequestSHA256: first.RequestHash}
	if _, e = s.act("target", staleDigest, false); e == nil {
		t.Fatal("old digest acknowledged revised brief")
	}
	if _, e = s.act("target", staleDigest, true); e == nil {
		t.Fatal("old digest closed revised brief with a reply")
	}
	good := MailboxAction{MessageID: revised.MessageID, Receipt: revised.Receipt, ObservedAt: now, RequestSHA256: revised.RequestHash, Body: "done"}
	if _, e = s.act("other", good, true); e == nil {
		t.Fatal("wrong recipient closed revised brief")
	}
	for _, src := range []string{"mirrored", "sidecar"} {
		mirrored := good
		mirrored.Source = src
		if _, e = s.act("target", mirrored, true); e == nil {
			t.Fatalf("%s relay counted as receiver terminal reply", src)
		}
	}
	if rows := s.page("target", 0).Messages; rows[1].ReplyState != "" {
		t.Fatal("refused attempts mutated reply state")
	}
	good.Source = "receiver"
	done, e := s.act("target", good, true)
	if e != nil {
		t.Fatal(e)
	}
	if done.ReplyState != "attempted_delivery_unknown" || done.RequestHash != revised.RequestHash || done.ReplyRequestSHA256 != revised.RequestHash || done.ToSession != "target" || done.FromSession != "coordinator" || done.CorrelationID != "task-67" {
		t.Fatalf("terminal reply not bound to request: %+v", done)
	}
}
