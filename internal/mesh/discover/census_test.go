package discover

import "testing"

func TestCensusInbound(t *testing.T) {
	ss := []Session{
		{SessionID: "a", Name: "ok", Tool: ToolClaude, Inbox: InboxUDS, Inbound: InboundAccept, InboundSource: "user"},
		{SessionID: "d", Name: "holder", Tool: ToolClaude, Inbox: InboxUDS, Inbound: InboundHold, InboundSource: "flag", InboundReason: "r-hold"},
		{SessionID: "c", Name: "refuser", Tool: ToolClaude, Inbox: InboxUDS, Inbound: InboundRefuse, InboundSource: "managed"},
		{SessionID: "b", Name: "unset", Tool: ToolClaude, Inbox: InboxUDS, Inbound: InboundUnknown, InboundReason: "no value"},
		{SessionID: "e", Name: "old-relay-row", Tool: ToolClaude, Inbox: InboxUDS},
		{SessionID: "f", Name: "no-socket", Tool: ToolClaude, Inbox: InboxNone, Inbound: InboundRefuse},
		{SessionID: "g", Name: "cx", Tool: ToolCodex, Inbox: InboxTmux, Inbound: InboundUnknown, InboundReason: ReasonCodexNoInbound},
	}
	c := CensusInbound(ss)
	if c.Want != "accept" || c.Claude != 5 || c.Accept != 1 || c.Hold != 1 || c.Refuse != 1 || c.Unknown != 2 {
		t.Fatalf("%+v", c)
	}
	if c.OK() || len(c.AtRisk) != 4 {
		t.Fatalf("%+v", c.AtRisk)
	}
	// sorted by session id, so the signature does not depend on scan order
	if c.AtRisk[0].SessionID != "b" || c.AtRisk[1].SessionID != "c" || c.AtRisk[2].SessionID != "d" || c.AtRisk[3].SessionID != "e" {
		t.Fatalf("%+v", c.AtRisk)
	}
	if c.AtRisk[3].Inbound != InboundUnknown || c.AtRisk[3].Reason != "row carries no inbound field" {
		t.Fatalf("%+v", c.AtRisk[3])
	}
	if c.AtRisk[2].Source != "flag" || c.AtRisk[2].Reason != "r-hold" {
		t.Fatalf("%+v", c.AtRisk[2])
	}

	rev := []Session{ss[4], ss[3], ss[2], ss[1], ss[0]}
	if CensusInbound(rev).Signature() != c.Signature() {
		t.Fatal("signature depends on row order")
	}
	fixed := append([]Session(nil), ss...)
	fixed[1].Inbound = InboundAccept
	if CensusInbound(fixed).Signature() == c.Signature() {
		t.Fatal("signature did not change when a holder became accept")
	}

	empty := CensusInbound(nil)
	if !empty.OK() || empty.Claude != 0 || empty.AtRisk == nil {
		t.Fatalf("%+v", empty)
	}
	all := CensusInbound(ss[:1])
	if !all.OK() || all.Accept != 1 {
		t.Fatalf("%+v", all)
	}
}
