package drain

import (
	"net"
	"strconv"
	"testing"
)

// The relay's wire msg_id and the relay base URL ride on the event.
func TestDrainEventKeepsRelayMsgID(t *testing.T) {
	r := newRig(t)
	r.stub.script(200, `{"verdict":"QUEUED","reason":"","msg_id":"wire-7"}`)
	r.st.setSessions("node-2", "s-one")
	r.check(t)
	if len(r.events) != 1 {
		t.Fatalf("events %+v", r.events)
	}
	addr, port := r.stub.hostPort(t)
	if ev := r.events[0]; ev.MsgID != "wire-7" || ev.Relay != "http://"+net.JoinHostPort(addr, strconv.Itoa(port)) {
		t.Fatalf("event %+v", ev)
	}
	r2 := newRig(t)
	r2.stub.script(404, `{"verdict":"NO_SESSION","reason":"none"}`)
	r2.st.setSessions("node-2", "s-one")
	r2.check(t)
	if ev := r2.events[0]; ev.MsgID != "" || ev.Relay != "" {
		t.Fatalf("no id: %+v", ev)
	}
}
