package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// netReport publishes one report for hid with the given net label ("" = an
// unknown net label) at t0+off.
func netReport(t *testing.T, s *Store, hid, tag, net string, off time.Duration) {
	t.Helper()
	l := unk(probe.AxisNet, "tailscale status --json failed")
	if net != "" {
		l = obs(probe.AxisNet, net)
	}
	at := t0.Add(off)
	if err := s.ApplyHostReport(context.Background(), report(hid, tag, 2, at, obs(probe.AxisCPU, "perf"), l), at); err != nil {
		t.Fatalf("ApplyHostReport %s at %v: %v", net, off, err)
	}
}

func hostState(t *testing.T, s *Store, hid string) model.Host {
	t.Helper()
	h, err := s.Host(context.Background(), hid)
	if err != nil {
		t.Fatalf("Host: %v", err)
	}
	return h
}

func TestRelayDrainAfterTenMinutes(t *testing.T) {
	s := newStore(t)
	activeHost(t, s, "node-3", 2)
	netReport(t, s, "node-3", model.TagAgentHost, "relay", time.Minute)
	netReport(t, s, "node-3", model.TagAgentHost, "relay", 10*time.Minute+59*time.Second)
	if h := hostState(t, s, "node-3"); h.State != model.HostActive {
		t.Fatalf("drained before 10 minutes of relay: %+v", h)
	}
	netReport(t, s, "node-3", model.TagAgentHost, "relay", 11*time.Minute)
	h := hostState(t, s, "node-3")
	if h.State != model.HostDraining || h.StateReason != RelayDrainReason || h.QuietDrain {
		t.Fatalf("want draining %q with sessions told, got %+v", RelayDrainReason, h)
	}
	if !h.StateSince.Equal(t0.Add(11 * time.Minute)) {
		t.Fatalf("state_since %v", h.StateSince)
	}
}

func TestRelayDrainUnknownKeepsStreakDirectResetsIt(t *testing.T) {
	s := newStore(t)
	activeHost(t, s, "node-3", 2)
	netReport(t, s, "node-3", model.TagAgentHost, "relay", 0)
	netReport(t, s, "node-3", model.TagAgentHost, "", 5*time.Minute) // unknown: neither starts nor clears
	netReport(t, s, "node-3", model.TagAgentHost, "relay", 10*time.Minute)
	if h := hostState(t, s, "node-3"); h.State != model.HostDraining {
		t.Fatalf("unknown label must not reset the relay start: %+v", h)
	}

	s2 := newStore(t)
	activeHost(t, s2, "node-4", 2)
	netReport(t, s2, "node-4", model.TagAgentHost, "relay", 0)
	netReport(t, s2, "node-4", model.TagAgentHost, "direct", 5*time.Minute)
	netReport(t, s2, "node-4", model.TagAgentHost, "relay", 6*time.Minute)
	netReport(t, s2, "node-4", model.TagAgentHost, "relay", 15*time.Minute)
	if h := hostState(t, s2, "node-4"); h.State != model.HostActive {
		t.Fatalf("a direct report must restart the 10 minutes: %+v", h)
	}
	netReport(t, s2, "node-4", model.TagAgentHost, "relay", 16*time.Minute)
	if h := hostState(t, s2, "node-4"); h.State != model.HostDraining {
		t.Fatalf("10 minutes from the restart should drain: %+v", h)
	}
}

func TestRelayUndrainAfterTwoDirectProbes(t *testing.T) {
	for _, back := range []string{"direct", "lan"} {
		t.Run(back, func(t *testing.T) {
			s := newStore(t)
			activeHost(t, s, "node-3", 2)
			netReport(t, s, "node-3", model.TagAgentHost, "relay", 0)
			netReport(t, s, "node-3", model.TagAgentHost, "relay", 10*time.Minute)
			netReport(t, s, "node-3", model.TagAgentHost, back, 11*time.Minute)
			if h := hostState(t, s, "node-3"); h.State != model.HostDraining {
				t.Fatalf("one %s probe must not undrain: %+v", back, h)
			}
			netReport(t, s, "node-3", model.TagAgentHost, "relay", 12*time.Minute) // breaks the streak
			netReport(t, s, "node-3", model.TagAgentHost, back, 13*time.Minute)
			if h := hostState(t, s, "node-3"); h.State != model.HostDraining {
				t.Fatalf("streak must restart after a relay report: %+v", h)
			}
			netReport(t, s, "node-3", model.TagAgentHost, back, 14*time.Minute)
			h := hostState(t, s, "node-3")
			if h.State != model.HostActive || h.StateReason != relayUndrainReason {
				t.Fatalf("two %s probes should undrain: %+v", back, h)
			}
			// The finance-pc was cleared: a fresh relay needs a fresh 10 minutes.
			netReport(t, s, "node-3", model.TagAgentHost, "relay", 15*time.Minute)
			netReport(t, s, "node-3", model.TagAgentHost, "relay", 24*time.Minute)
			if h := hostState(t, s, "node-3"); h.State != model.HostActive {
				t.Fatalf("relay start not cleared on undrain: %+v", h)
			}
		})
	}
}

func TestRelayNeverLiftsOperatorDrain(t *testing.T) {
	s := newStore(t)
	activeHost(t, s, "node-3", 2)
	if err := s.SetHostState(context.Background(), "node-3", model.HostDraining, "operator: disk swap", t0); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		netReport(t, s, "node-3", model.TagAgentHost, "direct", time.Duration(i)*time.Minute)
	}
	if h := hostState(t, s, "node-3"); h.State != model.HostDraining || h.StateReason != "operator: disk swap" {
		t.Fatalf("operator drain lifted or rewritten: %+v", h)
	}
}

func TestRelayDrainOnlyActiveAgentHosts(t *testing.T) {
	// A mobile-tagged host goes mobile, never relay-draining.
	s := newStore(t)
	activeHost(t, s, "lap", 2)
	netReport(t, s, "lap", model.TagMobile, "relay", 0)
	netReport(t, s, "lap", model.TagMobile, "relay", 20*time.Minute)
	if h := hostState(t, s, "lap"); h.State != model.HostMobile {
		t.Fatalf("mobile host: %+v", h)
	}
	// An unverified host is not drained either (nothing is placed on it).
	s2 := newStore(t)
	ensure(t, s2, "new")
	netReport(t, s2, "new", model.TagAgentHost, "relay", 0)
	netReport(t, s2, "new", model.TagAgentHost, "relay", 20*time.Minute)
	if h := hostState(t, s2, "new"); h.State != model.HostUnverified {
		t.Fatalf("unverified host: %+v", h)
	}
}
