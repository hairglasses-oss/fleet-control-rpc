package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ListFinalUsage reads systemd's cgroup counters on retained placement slices.
// A finished tmux server's scope disappears, but its placement slice can remain
// loaded. Require both an absent launch scope and TasksCurrent=0, so panes in
// sibling tmux-spawn scopes cannot be mistaken for a finished placement. A
// launch scope still loaded but not active (systemd stopped it at
// RuntimeMaxSec and it stays failed) counts as absent here; TasksCurrent=0 on
// the slice still has to hold.
func ListFinalUsage(ctx context.Context, r Runner, units []UnitState) ([]FinalUsage, error) {
	live := make(map[string]bool, len(units))
	for _, u := range units {
		if u.Active {
			live[u.Unit] = true
		}
	}
	out, err := r.Run(ctx, "systemctl", "--user", "list-units", "--all", "--plain", "--no-legend", "--output=json", "agent-agent_*.slice", "agent-job_*.slice")
	if err != nil {
		return nil, err
	}
	var slices []struct {
		Unit string `json:"unit"`
	}
	if err := json.Unmarshal(out, &slices); err != nil {
		return nil, err
	}
	var result []FinalUsage
	for _, sl := range slices {
		if !strings.HasPrefix(sl.Unit, "agent-") || !strings.HasSuffix(sl.Unit, ".slice") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(sl.Unit, "agent-"), ".slice")
		kind, encoded, ok := strings.Cut(name, "_")
		if !ok {
			continue
		}
		spec := LaunchSpec{Schema: SchemaLaunch, Kind: kind, PlacementID: strings.ReplaceAll(encoded, "_", "-"), Cmd: []string{"accounting"}}
		if Validate(spec) != "" || spec.PlacementSlice() != sl.Unit || live[spec.Unit()] {
			continue
		}
		b, err := r.Run(ctx, "systemctl", "--user", "show", sl.Unit, "-p", "Id,TasksCurrent,CPUUsageNSec,MemoryPeak,IOReadBytes,IOWriteBytes")
		if err != nil {
			continue
		}
		props := map[string]string{}
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if ok {
				props[k] = v
			}
		}
		if props["Id"] != sl.Unit || props["TasksCurrent"] != "0" {
			continue
		}
		counter := func(key string) *int64 {
			n, err := strconv.ParseInt(props[key], 10, 64)
			if err != nil || n < 0 {
				return nil
			}
			return &n
		}
		u := FinalUsage{PlacementID: spec.PlacementID, Unit: spec.Unit(), Slice: sl.Unit, PeakRSSBytes: counter("MemoryPeak")}
		if n := counter("CPUUsageNSec"); n != nil {
			seconds := float64(*n) / 1e9
			u.CPUSeconds = &seconds
		}
		if rd, wr := counter("IOReadBytes"), counter("IOWriteBytes"); rd != nil && wr != nil && *rd <= math.MaxInt64-*wr {
			n := *rd + *wr
			u.IOBytes = &n
		}
		result = append(result, u) // Terminal proof is useful even when all counters are unsupported.
	}
	return result, nil
}

// ValidateFinalUsage bounds identity and numeric values before persistence.
func ValidateFinalUsage(u FinalUsage) error {
	kind, _, ok := strings.Cut(u.Unit, "-")
	spec := LaunchSpec{Schema: SchemaLaunch, Kind: kind, PlacementID: u.PlacementID, Cmd: []string{"accounting"}}
	if !ok || Validate(spec) != "" || u.Unit != spec.Unit() || u.Slice != spec.PlacementSlice() {
		return fmt.Errorf("usage identity mismatch")
	}
	if u.CPUSeconds != nil && (math.IsNaN(*u.CPUSeconds) || math.IsInf(*u.CPUSeconds, 0) || *u.CPUSeconds < 0) {
		return fmt.Errorf("invalid cpu_s")
	}
	if u.PeakRSSBytes != nil && *u.PeakRSSBytes < 0 || u.IOBytes != nil && *u.IOBytes < 0 {
		return fmt.Errorf("negative usage counter")
	}
	return nil
}
