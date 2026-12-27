package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestIperf3PrevSample: a new sample on the same peer keeps the one it
// replaced as prev; a peer change, an empty peer, or a rejected report does
// not (the red controls).
func TestIperf3PrevSample(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	t0 := time.Date(2026, 11, 8, 18, 0, 0, 0, time.UTC)
	apply := func(peer, mbps string, at time.Time) {
		t.Helper()
		rep := report("node-1", model.TagAgentHost, 1, at)
		rep.Report.Facts = map[string]string{
			"net.iperf3_state": "observed", "net.iperf3_mbps": mbps,
			"net.iperf3_at": at.UTC().Format(time.RFC3339), "net.iperf3_peer": peer,
		}
		if err := s.ApplyHostReport(ctx, rep, at); err != nil {
			t.Fatal(err)
		}
	}
	host := func() *model.Iperf3Sample {
		t.Helper()
		h, err := getHost(ctx, s.db, "node-1")
		if err != nil || h.Iperf3 == nil {
			t.Fatalf("host %+v %v", h, err)
		}
		return h.Iperf3
	}
	prev := func(want float64, at time.Time) {
		t.Helper()
		got := host()
		if got.PrevMbps == nil || *got.PrevMbps != want || got.PrevAt == nil || !got.PrevAt.Equal(at) {
			t.Fatalf("prev = %v at %v, want %v at %v", got.PrevMbps, got.PrevAt, want, at)
		}
	}
	noPrev := func(why string) {
		t.Helper()
		if got := host(); got.PrevMbps != nil || got.PrevAt != nil {
			t.Fatalf("%s: prev = %v at %v", why, *got.PrevMbps, got.PrevAt)
		}
	}

	apply("", "3.7", t0) // a sample stored before peers were recorded
	noPrev("first sample")
	apply("studio-host-2", "250.32", t0.Add(26*time.Minute))
	noPrev("previous sample had no peer")
	apply("studio-host-2", "41", t0.Add(86*time.Minute))
	prev(250.32, t0.Add(26*time.Minute))
	if h := host(); h.Mbps != 41 || h.Peer != "studio-host-2" {
		t.Fatalf("current %+v", h)
	}
	// An older cached result changes nothing, prev included.
	apply("studio-host-2", "1", t0.Add(30*time.Minute))
	prev(250.32, t0.Add(26*time.Minute))
	// A peer change starts a new path.
	apply("workstation-alpha", "90", t0.Add(146*time.Minute))
	noPrev("peer changed")
	// An empty peer never chains, even after an empty one.
	apply("", "10", t0.Add(206*time.Minute))
	apply("", "11", t0.Add(266*time.Minute))
	noPrev("empty peer")
}
