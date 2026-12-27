package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func f64(v float64) *float64 { return &v }

func snapFor(t *testing.T, s *Store, hid string) model.HostSnapshot {
	t.Helper()
	snaps, err := s.Snapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, sn := range snaps {
		if sn.Host.Hid == hid {
			return sn
		}
	}
	t.Fatalf("no snapshot for %s", hid)
	return model.HostSnapshot{}
}

// TestRenewStoresPressure: a heartbeat's PSI reaches the snapshot; an unread
// field stays nil; a later heartbeat without a reading clears the old one
// instead of letting it outlive its heartbeat.
func TestRenewStoresPressure(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	if p := snapFor(t, s, "node-1").Pressure; p.CPUSomeAvg10 != nil || p.CPUSomeAvg60 != nil || p.MemSomeAvg10 != nil || p.IOSomeAvg10 != nil {
		t.Fatalf("before any heartbeat pressure = %+v, want all nil", p)
	}
	now := t0.Add(30 * time.Second)
	hb := agent.Heartbeat{
		Schema: agent.SchemaHeartbeat, Hid: "node-1", At: now, Load1: 70, NProc: 32,
		Pressure: &agent.Pressure{CPUSomeAvg10: f64(66.5), CPUSomeAvg60: f64(68.25), IOSomeAvg10: f64(0)},
	}
	if _, err := s.Renew(ctx, hb, now); err != nil {
		t.Fatal(err)
	}
	sn := snapFor(t, s, "node-1")
	p := sn.Pressure
	if sn.Load1 != 70 || sn.NProc != 32 || p.CPUSomeAvg10 == nil || *p.CPUSomeAvg10 != 66.5 || p.CPUSomeAvg60 == nil || *p.CPUSomeAvg60 != 68.25 {
		t.Fatalf("snapshot load %v/%d pressure %+v", sn.Load1, sn.NProc, p)
	}
	if p.IOSomeAvg10 == nil || *p.IOSomeAvg10 != 0 {
		t.Fatalf("a reported 0 must stay 0, got %v", p.IOSomeAvg10)
	}
	if p.MemSomeAvg10 != nil {
		t.Fatalf("mem was not reported, got %v", *p.MemSomeAvg10)
	}
	// Out-of-range values are dropped, not stored.
	hb.Pressure = &agent.Pressure{CPUSomeAvg10: f64(250), CPUSomeAvg60: f64(-1)}
	if _, err := s.Renew(ctx, hb, now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if p := snapFor(t, s, "node-1").Pressure; p.CPUSomeAvg10 != nil || p.CPUSomeAvg60 != nil || p.IOSomeAvg10 != nil {
		t.Fatalf("out-of-range or absent values kept: %+v", p)
	}
	hb.Pressure = &agent.Pressure{CPUSomeAvg60: f64(5)}
	if _, err := s.Renew(ctx, hb, now.Add(60*time.Second)); err != nil {
		t.Fatal(err)
	}
	hb.Pressure = nil
	if _, err := s.Renew(ctx, hb, now.Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	if p := snapFor(t, s, "node-1").Pressure; p.CPUSomeAvg60 != nil {
		t.Fatalf("a heartbeat with no reading must clear the previous one, got %v", *p.CPUSomeAvg60)
	}
}
