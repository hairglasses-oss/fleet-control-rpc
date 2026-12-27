package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

func applyAt(t *testing.T, s *Store, hid, tag string, at time.Time, labels ...probe.Label) model.Host {
	t.Helper()
	ctx := context.Background()
	if err := s.ApplyHostReport(ctx, report(hid, tag, 1, at, labels...), at); err != nil {
		t.Fatal(err)
	}
	h, err := s.Host(ctx, hid)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestMobileClearsWhenProbeReadsAlwaysOn is the node-3 latch: one
// probe read host=mobile at 8:56:30 PM PST, every later probe read
// host=alwayson, and the host stayed mobile, out of placement. Now a
// probe-set mobile state returns to active once it has held MobileClearAfter
// and a report reads host=alwayson, and not before.
func TestMobileClearsWhenProbeReadsAlwaysOn(t *testing.T) {
	s := newStore(t)
	activeHost(t, s, "node-3", 1)
	t1 := t0.Add(time.Minute)
	if h := applyAt(t, s, "node-3", model.TagAgentHost, t1, obs(probe.AxisHost, "mobile")); h.State != model.HostMobile || h.StateReason != MobileReason {
		t.Fatalf("after host=mobile: %+v", h)
	}
	early := t1.Add(MobileClearAfter - time.Second)
	if h := applyAt(t, s, "node-3", model.TagAgentHost, early, obs(probe.AxisHost, "alwayson")); h.State != model.HostMobile {
		t.Fatalf("lifted before MobileClearAfter: %+v", h)
	}
	late := t1.Add(MobileClearAfter)
	h := applyAt(t, s, "node-3", model.TagAgentHost, late, obs(probe.AxisHost, "alwayson"))
	if h.State != model.HostActive || h.StateReason != mobileClearReason || !h.StateSince.Equal(late) {
		t.Fatalf("not lifted after MobileClearAfter with host=alwayson: %+v", h)
	}
}

// TestMobileStaysWithoutAlwaysOnEvidence: nothing but an observed
// host=alwayson on a verified agent-host lifts mobile, and only a mobile the
// probe signal set.
func TestMobileStaysWithoutAlwaysOnEvidence(t *testing.T) {
	ctx := context.Background()
	later := t0.Add(time.Hour)
	cases := map[string]func(t *testing.T, s *Store) model.Host{
		"tag mobile, label alwayson": func(t *testing.T, s *Store) model.Host {
			applyAt(t, s, "h", model.TagMobile, t0.Add(time.Minute))
			return applyAt(t, s, "h", model.TagMobile, later, obs(probe.AxisHost, "alwayson"))
		},
		"host label unknown": func(t *testing.T, s *Store) model.Host {
			applyAt(t, s, "h", model.TagAgentHost, t0.Add(time.Minute), obs(probe.AxisHost, "mobile"))
			return applyAt(t, s, "h", model.TagAgentHost, later, unk(probe.AxisHost, "no power supply read"))
		},
		"no host label": func(t *testing.T, s *Store) model.Host {
			applyAt(t, s, "h", model.TagAgentHost, t0.Add(time.Minute), obs(probe.AxisHost, "mobile"))
			return applyAt(t, s, "h", model.TagAgentHost, later, obs(probe.AxisCPU, "perf"))
		},
		"mobile set by another reason": func(t *testing.T, s *Store) model.Host {
			if err := s.SetHostState(ctx, "h", model.HostMobile, "operator: travelling", t0); err != nil {
				t.Fatal(err)
			}
			return applyAt(t, s, "h", model.TagAgentHost, later, obs(probe.AxisHost, "alwayson"))
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			activeHost(t, s, "h", 1)
			if h := run(t, s); h.State != model.HostMobile {
				t.Fatalf("mobile lifted: %+v", h)
			}
		})
	}
}
