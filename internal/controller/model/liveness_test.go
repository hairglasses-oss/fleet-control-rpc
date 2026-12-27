package model

import (
	"testing"
	"time"
)

func TestHostLivenessBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 13, 14, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	for _, c := range []struct {
		name string
		hb   *time.Time
		want string
	}{
		{"never", nil, LiveNever},
		{"just now", at(0), LiveFresh},
		{"exactly the lease TTL", at(LeaseTTL), LiveFresh},
		{"one second past the TTL", at(LeaseTTL + time.Second), LiveUnknown},
		{"exactly lost-after", at(HostLostAfter), LiveUnknown},
		{"one second past lost-after", at(HostLostAfter + time.Second), LiveLost},
		{"a day", at(24 * time.Hour), LiveLost},
	} {
		if got := HostLiveness(c.hb, now); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	if HostLostAfter <= LeaseTTL {
		t.Fatalf("LOST must come after UNKNOWN: lost-after %v, TTL %v", HostLostAfter, LeaseTTL)
	}
}

func TestPartitionBrakeMajority(t *testing.T) {
	now := time.Date(2026, 11, 13, 14, 0, 0, 0, time.UTC)
	fresh, silent := now.Add(-10*time.Second), now.Add(-5*time.Minute)
	h := func(hid string, hb *time.Time) Host {
		return Host{Hid: hid, Tag: TagAgentHost, State: HostActive, LastHeartbeat: hb}
	}
	four := func(nSilent int) []Host {
		var hs []Host
		for i, hid := range []string{"a", "b", "c", "d"} {
			hb := &fresh
			if i < nSilent {
				hb = &silent
			}
			hs = append(hs, h(hid, hb))
		}
		return hs
	}
	if b := PartitionBrakeOf(four(2), now); b.Engaged || b.Considered != 4 || b.Silent != 2 {
		t.Errorf("2 of 4 silent is not a majority: %+v", b)
	}
	if b := PartitionBrakeOf(four(3), now); !b.Engaged || b.Silent != 3 || b.Reason != "majority_silent" {
		t.Errorf("3 of 4 silent engages: %+v", b)
	}
	// Hosts that never heartbeated, are mobile or untagged are not counted:
	// with them in, 2 silent of 6 would read as no majority; without, 2 of 3 is.
	hs := []Host{
		h("a", &silent), h("b", &silent), h("c", &fresh), h("never", nil),
		{Hid: "mob", Tag: TagAgentHost, State: HostMobile, LastHeartbeat: &fresh},
		{Hid: "untagged", Tag: "unknown", State: HostActive, LastHeartbeat: &fresh},
	}
	if b := PartitionBrakeOf(hs, now); !b.Engaged || b.Considered != 3 {
		t.Errorf("never/mobile/untagged hosts must not dilute the count: %+v", b)
	}
	if b := PartitionBrakeOf([]Host{h("a", &silent)}, now); b.Engaged || b.Reason != "fewer_than_two_hosts" {
		t.Errorf("one silent host is not a partition: %+v", b)
	}
	if b := PartitionBrakeOf(nil, now); b.Engaged {
		t.Errorf("no hosts: %+v", b)
	}
}
