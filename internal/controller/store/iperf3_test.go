package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func iperfFacts(state, mbps string, at time.Time) map[string]string {
	return map[string]string{"net.iperf3_state": state, "net.iperf3_mbps": mbps, "net.iperf3_at": at.UTC().Format(time.RFC3339), "net.iperf3_peer": "workstation-alpha"}
}

func seatMbps(t *testing.T, s *Store, now time.Time) *float64 {
	t.Helper()
	m, err := s.AccountingMetrics(context.Background(), now)
	if err != nil || len(m.Seats) != 1 {
		t.Fatalf("AccountingMetrics %+v %v", m.Seats, err)
	}
	return m.Seats[0].Iperf3Mbps
}

// TestIperf3SamplePersisted: an observed sample is stored and exported while
// under 2 h old; unknown runs and older cached results do not replace it.
func TestIperf3SamplePersisted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	t0 := time.Date(2026, 11, 8, 18, 0, 0, 0, time.UTC)
	apply := func(f map[string]string, now time.Time) {
		t.Helper()
		rep := report("node-1", model.TagAgentHost, 1, now)
		rep.Report.Facts = f
		if err := s.ApplyHostReport(ctx, rep, now); err != nil {
			t.Fatal(err)
		}
	}
	if v := seatMbps(t, s, t0); v != nil {
		t.Fatalf("no report yet, got %v", *v)
	}
	apply(iperfFacts("observed", "48.25", t0.Add(-10*time.Minute)), t0)
	if v := seatMbps(t, s, t0); v == nil || *v != 48.25 {
		t.Fatalf("want 48.25, got %v", v)
	}
	// The path is stored with its peer and read back on the host row.
	if h, err := getHost(ctx, s.db, "node-1"); err != nil || h.Iperf3 == nil || h.Iperf3.Peer != "workstation-alpha" ||
		h.Iperf3.Mbps != 48.25 || !h.Iperf3.At.Equal(t0.Add(-10*time.Minute)) {
		t.Fatalf("host row sample %+v %v", h.Iperf3, err)
	}
	apply(iperfFacts("unknown", "", t0), t0.Add(time.Minute))
	apply(iperfFacts("observed", "1.5", t0.Add(-time.Hour)), t0.Add(2*time.Minute)) // older cached result
	if v := seatMbps(t, s, t0.Add(3*time.Minute)); v == nil || *v != 48.25 {
		t.Fatalf("sample replaced: %v", v)
	}
	// Red controls: none of these is a sample.
	for _, f := range []map[string]string{
		iperfFacts("observed", "NaN", t0),
		iperfFacts("observed", "0", t0),
		iperfFacts("observed", "-3", t0),
		iperfFacts("observed", "99", t0.Add(time.Hour)), // from the future
		iperfFacts("skipped", "99", t0),
		{"net.iperf3_state": "observed", "net.iperf3_mbps": "99", "net.iperf3_at": "yesterday"},
	} {
		apply(f, t0)
		if v := seatMbps(t, s, t0); v == nil || *v != 48.25 {
			t.Fatalf("facts %v replaced the sample: %v", f, v)
		}
	}
	if v := seatMbps(t, s, t0.Add(-10*time.Minute).Add(2*time.Hour)); v != nil {
		t.Fatalf("2 h old sample still exported: %v", *v)
	}
	apply(iperfFacts("observed", "52", t0.Add(3*time.Hour)), t0.Add(3*time.Hour))
	if v := seatMbps(t, s, t0.Add(3*time.Hour)); v == nil || *v != 52 {
		t.Fatalf("newer sample not stored: %v", v)
	}
}

// TestIperf3MigrationAddsColumns: a store from before the columns gains them on Open.
func TestIperf3MigrationAddsColumns(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"iperf3_mbps", "iperf3_at"} {
		if _, err := s.DB().ExecContext(ctx, `ALTER TABLE fleet_hosts DROP COLUMN `+c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ensure(t, s, "node-1")
	if v := seatMbps(t, s, time.Now()); v != nil {
		t.Fatalf("migrated host has a sample: %v", *v)
	}
}
