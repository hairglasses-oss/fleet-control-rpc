package notify

import (
	"context"
	"testing"
)

// The relay's wire msg_id and the relay base URL ride on the event so the
// delivery ledger can poll it; a reply without an id leaves both empty.
func TestCompletionKeepsRelayMsgID(t *testing.T) {
	r := newRig(host("node-1", "studio-host", "studio-host.example.invalid", "198.51.100.1"))
	r.reply = `{"verdict":"QUEUED","reason":"","msg_id":"wire-123"}`
	p, rc := job("p-9", "studio-host/s1")
	ev := r.c.JobExited(context.Background(), p, rc)
	if ev.MsgID != "wire-123" || ev.Relay != "http://studio-host.example.invalid:7420" {
		t.Fatalf("event %+v", ev)
	}
	r.reply = `{"verdict":"NO_SESSION","reason":"no such session"}`
	p, rc = job("p-10", "studio-host/s2")
	if ev := r.c.JobExited(context.Background(), p, rc); ev.MsgID != "" || ev.Relay != "" {
		t.Fatalf("no id: event %+v", ev)
	}
}
