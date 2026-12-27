package discover

import (
	"sort"
	"strings"
)

// InboundRisk is one Claude session that will not take a relayed message as a
// prompt: its derived crossSessionInbound is not accept.
type InboundRisk struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
	Inbound   string `json:"inbound"`
	Source    string `json:"inbound_source,omitempty"`
	Reason    string `json:"inbound_reason,omitempty"`
}

// InboundCensus counts the deliverable Claude sessions of one report by
// derived inbound value. Want is always accept: a hold or refuse receiver, or
// one whose value could not be derived, answers QUEUED on the wire and then
// does not deliver. It is built from a report and sends nothing.
type InboundCensus struct {
	Want    string        `json:"want"`
	Claude  int           `json:"claude_uds"`
	Accept  int           `json:"accept"`
	Hold    int           `json:"hold"`
	Refuse  int           `json:"refuse"`
	Unknown int           `json:"unknown"`
	AtRisk  []InboundRisk `json:"at_risk"`
}

// CensusInbound reads Claude rows that have an inbox socket. Codex rows have
// no inbound control and rows without a socket cannot be messaged at all, so
// neither is counted. A row with no inbound field (a report from a relay that
// predates it) counts as unknown.
func CensusInbound(ss []Session) InboundCensus {
	c := InboundCensus{Want: InboundAccept, AtRisk: []InboundRisk{}}
	for _, s := range ss {
		if s.Tool != ToolClaude || s.Inbox != InboxUDS {
			continue
		}
		c.Claude++
		v := s.Inbound
		switch v {
		case InboundAccept:
			c.Accept++
			continue
		case InboundHold:
			c.Hold++
		case InboundRefuse:
			c.Refuse++
		default:
			v = InboundUnknown
			c.Unknown++
		}
		reason := s.InboundReason
		if s.Inbound == "" {
			reason = "row carries no inbound field"
		}
		c.AtRisk = append(c.AtRisk, InboundRisk{SessionID: s.SessionID, Name: s.Name, Inbound: v, Source: s.InboundSource, Reason: reason})
	}
	sort.Slice(c.AtRisk, func(i, j int) bool { return c.AtRisk[i].SessionID < c.AtRisk[j].SessionID })
	return c
}

// OK reports whether every counted session accepts.
func (c InboundCensus) OK() bool { return len(c.AtRisk) == 0 }

// Signature changes when the counts or the set of at-risk sessions change, so
// a caller can log a census once per change instead of once per scan.
func (c InboundCensus) Signature() string {
	var b strings.Builder
	b.WriteString(itoa(c.Accept))
	for _, r := range c.AtRisk {
		b.WriteString("|" + r.SessionID + "=" + r.Inbound + ":" + r.Source)
	}
	return b.String()
}
