package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func floorRows(t *testing.T, s *Store, peer string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM iperf3_samples WHERE host='node-1' AND peer=?`, peer).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func floorApply(t *testing.T, s *Store, peer string, mbps float64, at, now time.Time) {
	t.Helper()
	rep := report("node-1", model.TagAgentHost, 1, now)
	rep.Report.Facts = map[string]string{
		"net.iperf3_state": "observed", "net.iperf3_mbps": fmt.Sprint(mbps),
		"net.iperf3_at": at.UTC().Format(time.RFC3339), "net.iperf3_peer": peer,
	}
	if err := s.ApplyHostReport(context.Background(), rep, now); err != nil {
		t.Fatal(err)
	}
}

func floorOf(t *testing.T, s *Store, peer string, now time.Time) (float64, int) {
	t.Helper()
	fl, err := s.Iperf3Floor(context.Background(), "node-1", peer, now)
	if err != nil {
		t.Fatal(err)
	}
	return fl.Mbps, fl.Samples
}

// TestIperf3FloorOldest: the floor reports when its oldest in-window sample
// was taken, so the API can say how thin the floor is.
func TestIperf3FloorOldest(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-1")
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	floorApply(t, s, "p", 9, base.Add(-30*time.Hour), base.Add(-30*time.Hour)) // outside the 24 h window
	floorApply(t, s, "p", 50, base, base)
	floorApply(t, s, "p", 70, base.Add(time.Hour), base.Add(time.Hour))
	fl, err := s.Iperf3Floor(context.Background(), "node-1", "p", base.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if fl.Mbps != 50 || fl.Samples != 2 || !fl.Oldest.Equal(base) {
		t.Fatalf("floor = %+v, want 50 over 2, oldest %v", fl, base)
	}
}

// TestIperf3FloorDedupe: a heartbeat re-sending the stored sample, and an
// older cached one, add no row; a new sample does.
func TestIperf3FloorDedupe(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-1")
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	floorApply(t, s, "p", 100, base, base)
	floorApply(t, s, "p", 100, base, base.Add(time.Minute))   // same sample again
	floorApply(t, s, "p", 100, base, base.Add(2*time.Minute)) // and again
	floorApply(t, s, "p", 5, base.Add(-time.Hour), base)      // older cached result
	if n := floorRows(t, s, "p"); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
	floorApply(t, s, "p", 40, base.Add(time.Hour), base.Add(time.Hour))
	if f, n := floorOf(t, s, "p", base.Add(time.Hour)); f != 40 || n != 2 {
		t.Fatalf("floor = %v over %d, want 40 over 2", f, n)
	}
}

// TestIperf3FloorPrune: 30 samples keep the newest 24; rows older than 7 days
// go; and the floor only looks 24 h back.
func TestIperf3FloorPrune(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-1")
	base := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	var last time.Time
	for i := 0; i < 30; i++ {
		last = base.Add(time.Duration(i) * time.Minute)
		floorApply(t, s, "p", float64(100+i), last, last)
	}
	if n := floorRows(t, s, "p"); n != 24 {
		t.Fatalf("rows = %d, want 24", n)
	}
	// The six oldest (100..105) were pruned, so the floor is 106.
	if f, n := floorOf(t, s, "p", last); f != 106 || n != 24 {
		t.Fatalf("floor = %v over %d, want 106 over 24", f, n)
	}

	// 7-day cutoff: a sample 8 days older than the next one is pruned on insert.
	s2 := newStore(t)
	ensure(t, s2, "node-1")
	old := base.Add(-8 * 24 * time.Hour)
	floorApply(t, s2, "p", 1, old, old)
	if n := floorRows(t, s2, "p"); n != 1 {
		t.Fatalf("old sample rows = %d, want 1", n)
	}
	floorApply(t, s2, "p", 50, base, base)
	if n := floorRows(t, s2, "p"); n != 1 {
		t.Fatalf("rows after 7-day prune = %d, want 1", n)
	}
	if f, n := floorOf(t, s2, "p", base); f != 50 || n != 1 {
		t.Fatalf("floor = %v over %d, want 50 over 1", f, n)
	}

	// Within 7 days but outside 24 h: kept, not in the floor window.
	s3 := newStore(t)
	ensure(t, s3, "node-1")
	floorApply(t, s3, "p", 2, base.Add(-48*time.Hour), base.Add(-48*time.Hour))
	floorApply(t, s3, "p", 60, base.Add(-time.Hour), base.Add(-time.Hour))
	floorApply(t, s3, "p", 70, base, base)
	if n := floorRows(t, s3, "p"); n != 3 {
		t.Fatalf("rows = %d, want 3 (2 days is inside the 7-day keep)", n)
	}
	if f, n := floorOf(t, s3, "p", base); f != 60 || n != 2 {
		t.Fatalf("floor = %v over %d, want 60 over 2 (the 48 h-old 2 mbps is outside 24 h)", f, n)
	}
}

// TestIperf3FloorPeerSwitch: the floor uses only rows on the asked peer, and an
// empty peer is no path.
func TestIperf3FloorPeerSwitch(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-1")
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	floorApply(t, s, "a", 10, base, base)
	floorApply(t, s, "a", 20, base.Add(time.Minute), base.Add(time.Minute))
	floorApply(t, s, "b", 500, base.Add(2*time.Minute), base.Add(2*time.Minute))
	now := base.Add(3 * time.Minute)
	if f, n := floorOf(t, s, "b", now); f != 500 || n != 1 {
		t.Fatalf("b floor = %v over %d, want 500 over 1 (a's 10 must not leak)", f, n)
	}
	if f, n := floorOf(t, s, "a", now); f != 10 || n != 2 {
		t.Fatalf("a floor = %v over %d, want 10 over 2", f, n)
	}
	floorApply(t, s, "", 3, base.Add(4*time.Minute), base.Add(4*time.Minute))
	if _, n := floorOf(t, s, "", now.Add(2*time.Minute)); n != 0 {
		t.Fatalf("empty peer samples = %d, want 0", n)
	}
	if n := floorRows(t, s, ""); n != 0 {
		t.Fatalf("empty-peer rows stored = %d", n)
	}
}

// TestIperf3FloorMigrateSeed: a store whose fleet_hosts already holds a
// current and previous sample seeds the history once, idempotently.
func TestIperf3FloorMigrateSeed(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	if _, err := s.db.Exec(`UPDATE fleet_hosts SET iperf3_peer='p', iperf3_mbps=80, iperf3_at=?, iperf3_prev_mbps=30, iperf3_prev_at=? WHERE hid='node-1'`,
		ts(base), ts(base.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // second run proves idempotence
		if err := migrateHosts(ctx, s.db); err != nil {
			t.Fatal(err)
		}
	}
	if f, n := floorOf(t, s, "p", base); f != 30 || n != 2 {
		t.Fatalf("seeded floor = %v over %d, want 30 over 2", f, n)
	}
}
