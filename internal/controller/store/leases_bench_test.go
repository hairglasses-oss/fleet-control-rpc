package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

func benchStore(b *testing.B, seats int) *Store {
	b.Helper()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(b.TempDir(), "fcp.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })
	const hid = "node-1"
	rh := model.RegistryHost{Hid: hid, RegistryName: hid + "-reg", SSHAlias: hid, Platform: "linux"}
	if err := s.EnsureHost(ctx, rh, t0); err != nil {
		b.Fatal(err)
	}
	if err := s.ApplyHostReport(ctx, report(hid, model.TagAgentHost, seats, t0, obs(probe.AxisCPU, "perf")), t0); err != nil {
		b.Fatal(err)
	}
	v := t0
	if err := s.SetVerification(ctx, hid, &v, "digest-a", t0); err != nil {
		b.Fatal(err)
	}
	if err := s.SetHostState(ctx, hid, model.HostActive, "verified", t0); err != nil {
		b.Fatal(err)
	}
	return s
}

// BenchmarkReserveRelease measures one placement row insert, one lease
// acquire and one release, each in its own BEGIN IMMEDIATE transaction.
func BenchmarkReserveRelease(b *testing.B) {
	ctx := context.Background()
	s := benchStore(b, 1)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := fmt.Sprintf("b%d", i)
		if err := s.CreatePlacement(ctx, newPlacement(id, model.PlQueued, t0)); err != nil {
			b.Fatal(err)
		}
		if _, err := s.Acquire(ctx, "node-1", id, "node-1/sess-a", "job-"+id+".scope", t0); err != nil {
			b.Fatal(err)
		}
		if err := s.Release(ctx, id, "released", nil, t0); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRenew measures one heartbeat that renews one live lease.
func BenchmarkRenew(b *testing.B) {
	ctx := context.Background()
	s := benchStore(b, 1)
	if err := s.CreatePlacement(ctx, newPlacement("p", model.PlQueued, t0)); err != nil {
		b.Fatal(err)
	}
	if _, err := s.Acquire(ctx, "node-1", "p", "node-1/sess-a", "job-p.scope", t0); err != nil {
		b.Fatal(err)
	}
	hb := agent.Heartbeat{
		Schema: agent.SchemaHeartbeat, Hid: "node-1", At: t0,
		Units: []agent.UnitState{{Unit: "job-p.scope", PlacementID: "p", Active: true}},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := s.Renew(ctx, hb, t0)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Outcomes) != 1 || res.Outcomes[0].Verdict != "renewed" {
			b.Fatalf("outcome %+v", res.Outcomes)
		}
	}
}
