package place

import (
	"fmt"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// BenchmarkEligibleLimited measures the full check list for one eligible host
// and a request with three class constraints.
func BenchmarkEligibleLimited(b *testing.B) {
	snap := snapOf("node-1")
	req := model.Request{Classes: map[string]string{"cpu": "perf", "mem": "l+", "gpu": "cuda"}}
	rc := okReceipt("node-1")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if c := EligibleLimited(snap, req, t0, rc, exclude.Policy{}, Limits{}); !c.Eligible {
			b.Fatalf("not eligible: %v", c.Reasons)
		}
	}
}

// BenchmarkDecideEightHosts measures eligibility plus ranking over eight hosts.
func BenchmarkDecideEightHosts(b *testing.B) {
	var snaps []model.HostSnapshot
	for i := 0; i < 8; i++ {
		snaps = append(snaps, snapOf(fmt.Sprintf("node-%d", i)))
	}
	req := model.Request{Classes: map[string]string{"cpu": "perf"}}
	read := func(hid string) Receipt { return okReceipt(hid) }
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if d := DecideLimited(snaps, req, t0, read, exclude.Policy{}, Limits{}); d.Chosen == "" {
			b.Fatal("no host chosen")
		}
	}
}
