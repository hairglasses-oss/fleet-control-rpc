package model

import "time"

// Host liveness (two-stage lease expiry, slice 1). A host that stops
// heartbeating is first UNKNOWN (past LeaseTTL: its leases expire, but its work
// may still be running), then LOST (past HostLostAfter: long enough that a blip
// no longer explains it). Liveness is a read: it settles nothing. An expired
// lease never settles a running operation, and a seat stays fenced while its
// placement is active, whatever the host's liveness.
const (
	LiveFresh   = "FRESH"   // heartbeat within LeaseTTL
	LiveUnknown = "UNKNOWN" // silent past LeaseTTL, up to HostLostAfter
	LiveLost    = "LOST"    // silent past HostLostAfter
	LiveNever   = "NEVER"   // no heartbeat ever recorded
)

const LiveNoHeartbeatExpected = "no-heartbeat-expected"

// HostLostAfter is the second stage: a host silent this long reads LOST. One
// value for every host; a per-class grace (always-on vs mobile) waits for a host
// class field the model does not have yet.
const HostLostAfter = 10 * time.Minute

// HostLiveness classifies a host by its last heartbeat. The boundaries are
// inclusive on the live side: exactly LeaseTTL is FRESH, exactly HostLostAfter
// is UNKNOWN.
func HostLiveness(hb *time.Time, now time.Time) string {
	if hb == nil {
		return LiveNever
	}
	switch age := now.Sub(*hb); {
	case age <= LeaseTTL:
		return LiveFresh
	case age <= HostLostAfter:
		return LiveUnknown
	}
	return LiveLost
}

// PartitionBrake is the mass-partition brake. When more than half of the
// considered hosts are silent at once, the likely cause is the controller's own
// link, not the hosts. Automatic re-attempts then pause, so queued work does not
// burn its retry cap against hosts that only look gone. Considered hosts carry the
// agent-host tag, have heartbeated at least once and are not mobile (a mobile host
// may sleep). Silent hosts are the considered ones that are not FRESH. The brake
// needs at least two considered hosts: one silent host is that host's problem.
type PartitionBrake struct {
	Engaged    bool   `json:"engaged"`
	Considered int    `json:"considered"`
	Silent     int    `json:"silent"`
	Reason     string `json:"reason"`
}

// PartitionBrakeOf computes the brake over every host row at now.
func PartitionBrakeOf(hosts []Host, now time.Time) PartitionBrake {
	var b PartitionBrake
	for _, h := range hosts {
		if h.Tag != TagAgentHost || h.State == HostMobile || h.LastHeartbeat == nil {
			continue
		}
		b.Considered++
		if HostLiveness(h.LastHeartbeat, now) != LiveFresh {
			b.Silent++
		}
	}
	switch {
	case b.Considered < 2:
		b.Reason = "fewer_than_two_hosts"
	case b.Silent*2 > b.Considered:
		b.Engaged, b.Reason = true, "majority_silent"
	default:
		b.Reason = "majority_fresh"
	}
	return b
}
