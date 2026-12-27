package store

import (
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestParseResources(t *testing.T) {
	now := time.Date(2026, 11, 13, 18, 40, 0, 0, time.UTC)
	r := parseResources(map[string]string{
		"disk.root.size_bytes": "1000", "disk.root.avail_bytes": "80", "disk.root.fstype": "btrfs",
		"disk.data.size_bytes": "10", "disk.data.avail_bytes": "11", // avail over size: dropped
		"mem.swap_used_bytes": "42", "mem.available_min_bytes": "-1", // negative: dropped
		"cpu.throttle_count": "7", "disk.bogus.size_bytes": "5",
	}, now)
	if r == nil || !r.ObservedAt.Equal(now) || len(r.Disk) != 1 || r.Disk[0] != (model.DiskMount{Name: "root", FSType: "btrfs", SizeBytes: 1000, AvailBytes: 80}) {
		t.Fatalf("resources %+v", r)
	}
	if r.SwapUsedBytes == nil || *r.SwapUsedBytes != 42 || r.MemAvailableMinBytes != nil || r.ThrottleCount == nil || *r.ThrottleCount != 7 {
		t.Fatalf("mem/throttle %+v", r)
	}
	bad := parseResources(map[string]string{"disk.root.size_bytes": "1000", "disk.root.avail_bytes": "5", "disk.root.fstype": "Bad Type"}, now)
	if bad == nil || bad.Disk[0].FSType != "" {
		t.Fatalf("bad fstype kept: %+v", bad)
	}
	if parseResources(map[string]string{"compositor": "niri"}, now) != nil {
		t.Fatal("report without resource facts must clear the group")
	}
	rtt := parseResources(map[string]string{"net.lan_target": "workstation-alpha", "net.ping_ms_avg": "0.8", "net.ping_ms_max": "30"}, now)
	if rtt == nil || rtt.RTTTarget != "workstation-alpha" || rtt.RTTAvgMs == nil || *rtt.RTTAvgMs != 0.8 || rtt.RTTMaxMs == nil || *rtt.RTTMaxMs != 30 {
		t.Fatalf("rtt %+v", rtt)
	}
	maxOnly := parseResources(map[string]string{"net.lan_target": "node-2", "net.ping_ms_max": "12.5", "net.ping_ms_avg": "-1"}, now)
	if maxOnly == nil || maxOnly.RTTAvgMs != nil || maxOnly.RTTMaxMs == nil || *maxOnly.RTTMaxMs != 12.5 {
		t.Fatalf("max-only rtt %+v", maxOnly)
	}
	for name, f := range map[string]map[string]string{
		"no target":   {"net.ping_ms_max": "3"},
		"bad target":  {"net.lan_target": "a b", "net.ping_ms_max": "3"},
		"NaN":         {"net.lan_target": "x", "net.ping_ms_max": "NaN"},
		"over bound":  {"net.lan_target": "x", "net.ping_ms_max": "60001"},
		"target only": {"net.lan_target": "x"},
	} {
		if got := parseResources(f, now); got != nil {
			t.Errorf("%s: kept %+v", name, got)
		}
	}
	// Replace, not merge: a later report without the facts clears them.
	prev := model.HostFacts{Resources: r}
	if next := parseHostFacts(prev, map[string]string{"compositor": "niri"}, now); next.Resources != nil {
		t.Fatalf("stale resources kept: %+v", next.Resources)
	}
}
