package relay

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

func sessionsWith(values ...string) []discover.Session {
	out := make([]discover.Session, 0, len(values))
	for i, v := range values {
		out = append(out, discover.Session{SessionID: "sid-" + string(rune('a'+i)), Name: "n" + string(rune('a'+i)), Tool: discover.ToolClaude, Inbox: discover.InboxUDS, Inbound: v, InboundSource: "user"})
	}
	return out
}

// The census reaches the risk sink once per change and only while a session
// is not on accept; an unchanged scan and an all-accept scan are silent there.
func TestInboundCensusReportedOncePerChange(t *testing.T) {
	f := newFix(t, nil, nil)
	var lines []string
	f.r.OnInboundRisk(func(line string) { lines = append(lines, line) })
	scan := func(values ...string) {
		ss := sessionsWith(values...)
		f.r.disc = func(context.Context) (discover.Report, []discover.Local) {
			return discover.Report{Schema: discover.Schema, Host: "node-2", Sessions: ss}, nil
		}
		f.r.Rescan(context.Background())
	}

	scan("accept", "hold")
	if len(lines) != 1 {
		t.Fatalf("first at-risk scan: %d lines", len(lines))
	}
	var doc struct {
		Event  string   `json:"event"`
		Host   string   `json:"host"`
		Want   string   `json:"want"`
		Accept int      `json:"accept"`
		Hold   int      `json:"hold"`
		AtRisk []string `json:"at_risk"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &doc); err != nil {
		t.Fatalf("not one JSON line: %v: %q", err, lines[0])
	}
	if doc.Event != "inbound_census" || doc.Host != "node-2" || doc.Want != "accept" || doc.Accept != 1 || doc.Hold != 1 || len(doc.AtRisk) != 1 || doc.AtRisk[0] != "nb=hold:user" {
		t.Fatalf("%+v", doc)
	}

	scan("accept", "hold")
	if len(lines) != 1 {
		t.Fatalf("unchanged scan logged again: %d", len(lines))
	}
	scan("accept", "accept")
	if len(lines) != 1 {
		t.Fatalf("all-accept scan reached the risk sink: %d", len(lines))
	}
	scan("accept", "refuse")
	if len(lines) != 2 {
		t.Fatalf("a new refuser was not reported: %d", len(lines))
	}
	scan("refuse", "accept")
	if len(lines) != 3 {
		t.Fatalf("a different at-risk session was not reported: %d", len(lines))
	}
}
