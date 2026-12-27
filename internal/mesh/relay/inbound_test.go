package relay

import (
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

func setInbound(f *fix, sid, value, source, reason string) {
	f.r.mu.Lock()
	defer f.r.mu.Unlock()
	for i := range f.r.locals {
		if f.r.locals[i].SessionID == sid {
			f.r.locals[i].Inbound, f.r.locals[i].InboundSource, f.r.locals[i].InboundReason = value, source, reason
		}
	}
}

// A receiver on refuse drops the frame without a status frame, so the relay
// answers before dialing: nothing may reach the inbox socket.
func TestRefusingReceiverIsNotDialed(t *testing.T) {
	f := newFix(t, nil, nil)
	setInbound(f, "sid-a", discover.InboundRefuse, discover.InboundSourceUser, "crossSessionInbound=refuse in user settings")
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "orch", Body: "to a refuser", MsgID: "sid-a"})
	if code != 502 || res.Verdict != "REFUSED_BY_RECEIVER" {
		t.Fatalf("%d %+v", code, res)
	}
	if res.ToSession != "sid-a" || res.MsgID != "" || !strings.Contains(res.Reason, "user settings") || !strings.Contains(res.Reason, "not dialed") {
		t.Fatalf("%+v", res)
	}
	select {
	case b := <-f.got:
		t.Fatalf("inbox was dialed: %s", b)
	case <-time.After(300 * time.Millisecond):
	}
	// The refusal is not remembered as a delivery: the same body goes through
	// once the receiver accepts.
	setInbound(f, "sid-a", discover.InboundAccept, discover.InboundSourceUser, "crossSessionInbound=accept in user settings")
	res, code = post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "orch", Body: "to a refuser", MsgID: "sid-a"})
	if code != 202 || res.Verdict != "QUEUED" || strings.Contains(res.Reason, "HELD_EXPECTED") {
		t.Fatalf("%d %+v", code, res)
	}
}

func TestHoldingReceiverStaysQueuedWithNote(t *testing.T) {
	f := newFix(t, nil, nil)
	setInbound(f, "sid-a", discover.InboundHold, discover.InboundSourceFlag, "crossSessionInbound=hold in flag settings")
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "orch", Body: "to a holder", MsgID: "sid-a"})
	if code != 202 || res.Verdict != "QUEUED" {
		t.Fatalf("%d %+v", code, res)
	}
	if !strings.Contains(res.Reason, "HELD_EXPECTED") || !strings.Contains(res.Reason, "flag settings") || res.MsgID == "" {
		t.Fatalf("%+v", res)
	}
	select {
	case <-f.got:
	case <-time.After(2 * time.Second):
		t.Fatal("a held receiver is still dialed; the inbox got nothing")
	}
}

func TestUnknownInboundIsDialedWithoutNote(t *testing.T) {
	f := newFix(t, nil, nil)
	setInbound(f, "sid-a", discover.InboundUnknown, "", "cannot read user (permission denied)")
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "orch", Body: "to an unknown", MsgID: "sid-a"})
	if code != 202 || res.Verdict != "QUEUED" || strings.Contains(res.Reason, "HELD_EXPECTED") {
		t.Fatalf("%d %+v", code, res)
	}
}
