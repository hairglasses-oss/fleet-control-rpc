package collab

import (
	"strings"
	"testing"
	"time"
)

func TestKernelCapacityEvidence(t *testing.T) {
	base := `{"schema":"hg-psi-fleet/v1","ts":1000,"stale_s":30,"hosts":{"node-4":{"record":{"ts":995},"fresh":true,"psi_ok":true,"cpu_psi_avg10":0,"mem_psi_avg10":0,"io_psi_avg10":0,"mem_avail_pct":70}}}`
	cases := []struct{ name, from, to, reason string }{
		{"idle", "", "", ""},
		{"memory pressure", `"mem_psi_avg10":0`, `"mem_psi_avg10":20`, "psi_pressure_clamped"},
		{"no available memory", `"mem_avail_pct":70`, `"mem_avail_pct":0`, "no_available_memory"},
		{"missing measurement", `"io_psi_avg10":0`, `"io_psi_avg10":null`, "incomplete_capacity_sample"},
		{"invalid percentage", `"mem_avail_pct":70`, `"mem_avail_pct":110`, "incomplete_capacity_sample"},
		{"kernel unavailable", `"psi_ok":true`, `"psi_ok":false`, "incomplete_capacity_sample"},
		{"stale publisher", `"ts":1000`, `"ts":960`, "stale_capacity_sample"},
		{"stale host", `"ts":995`, `"ts":950`, "stale_capacity_sample"},
		{"future source", `"ts":995`, `"ts":1020`, "stale_capacity_sample"},
		{"host marked stale", `"fresh":true`, `"fresh":false`, "stale_capacity_sample"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			data := strings.Replace(base, tt.from, tt.to, 1)
			samples, err := decodeKernelCapacity([]byte(data), time.Unix(1005, 0))
			if err != nil {
				t.Fatal(err)
			}
			if reason := observedCapacityRefusal("node-4", samples, nil); reason != tt.reason {
				t.Errorf("reason = %q, want %q", reason, tt.reason)
			}
		})
	}
	sample := kernelCapacity{AvailablePercent: 32}
	samples := map[string]kernelCapacity{"cloud-2": sample, "cloud-3": sample, "owner-wsl-2": sample, "owner-wsl-1": sample, "owner-wsl-3": sample, "assoc-consented-wsl": sample, "assoc-observe-wsl": sample}
	running := map[string]bool{"cloud-3": true, "cloud-4": true}
	for _, tt := range []struct{ host, reason string }{
		{"cloud-2", "spot_not_running_or_absent"},
		{"cloud-3", ""},
		{"cloud-4", "capacity_sample_missing"},
		{"node-4", "capacity_sample_missing"},
		{"owner-wsl-2", ""},
		{"owner-wsl-1", ""},
		{"owner-wsl-3", ""},
		{"assoc-consented-wsl", "associate_planning_only"},
		{"assoc-observe-wsl", "associate_planning_only"},
		{"fenced-host-1", "host_not_compute_target"},
		{"restricted-org-box", "host_not_compute_target"},
	} {
		if reason := observedCapacityRefusal(tt.host, samples, running); reason != tt.reason {
			t.Errorf("%s reason = %q, want %q", tt.host, reason, tt.reason)
		}
	}
	if reason := observedCapacityRefusal("cloud-3", samples, nil); reason != "spot_inventory_unknown" {
		t.Errorf("inventory error: got %s", reason)
	}
}
