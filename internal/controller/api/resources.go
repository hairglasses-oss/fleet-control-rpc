package api

import (
	"context"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Host resource facts on /v1/hosts and /metrics (disk, memory and
// throttle).

// ResourcesFreshFor is how old a resource report may be and still count in
// the disk gauges; older reports show on /v1/hosts with stale=true.
const ResourcesFreshFor = 15 * time.Minute

// DiskLowRatio is the free-space fraction under which a mount counts as low:
// the host standard's "free space below 10%" alert.
const DiskLowRatio = 0.10

type diskView struct {
	model.DiskMount
	FreeRatio float64 `json:"free_ratio"`
	Low       bool    `json:"low"`
}

type resourcesView struct {
	ObservedAt           time.Time  `json:"observed_at"`
	Stale                bool       `json:"stale"`
	Disk                 []diskView `json:"disk,omitempty"`
	MemAvailableMinBytes *int64     `json:"mem_available_min_bytes,omitempty"`
	MemAvailableWindowS  *int64     `json:"mem_available_window_s,omitempty"`
	SwapUsedBytes        *int64     `json:"swap_used_bytes,omitempty"`
	SwapFreeBytes        *int64     `json:"swap_free_bytes,omitempty"`
	ThrottleCount        *int64     `json:"throttle_count,omitempty"`
	ThrottleCPUs         *int64     `json:"throttle_cpus,omitempty"`
	RTTTarget            string     `json:"rtt_target,omitempty"`
	RTTAvgMs             *float64   `json:"rtt_avg_ms,omitempty"`
	RTTMaxMs             *float64   `json:"rtt_max_ms,omitempty"`
}

func resourcesOf(f model.HostFacts, now time.Time) *resourcesView {
	r := f.Resources
	if r == nil {
		return nil
	}
	v := &resourcesView{
		ObservedAt: r.ObservedAt.UTC(), Stale: now.Sub(r.ObservedAt) > ResourcesFreshFor,
		MemAvailableMinBytes: r.MemAvailableMinBytes, MemAvailableWindowS: r.MemAvailableWindowS,
		SwapUsedBytes: r.SwapUsedBytes, SwapFreeBytes: r.SwapFreeBytes,
		ThrottleCount: r.ThrottleCount, ThrottleCPUs: r.ThrottleCPUs,
		RTTTarget: r.RTTTarget, RTTAvgMs: r.RTTAvgMs, RTTMaxMs: r.RTTMaxMs,
	}
	for _, d := range r.Disk {
		if d.SizeBytes <= 0 {
			continue
		}
		ratio := d.FreeRatio()
		v.Disk = append(v.Disk, diskView{DiskMount: d, FreeRatio: ratio, Low: ratio < DiskLowRatio})
	}
	return v
}

// Uptime windows on /v1/hosts; the gauge reads UptimeGaugeWindow.
const (
	UptimeShortWindow = 24 * time.Hour
	UptimeLongWindow  = 7 * 24 * time.Hour
	UptimeGaugeWindow = UptimeShortWindow
)

// UptimeMinExpectedMinutes is how many completed minutes a host needs in the
// gauge window before it counts in fleet_host_uptime_ratio_min: one missed
// minute in the first ten would otherwise read as 90% uptime.
const UptimeMinExpectedMinutes = 60

type uptimeView struct {
	H24 *model.Uptime `json:"24h,omitempty"`
	D7  *model.Uptime `json:"7d,omitempty"`
}

type uptimeMaps struct{ h24, d7 map[string]model.Uptime }

// loadUptimes reads both windows once per request; a store without uptime
// support yields empty maps (every host's uptime absent).
func (s *Server) loadUptimes(ctx context.Context, now time.Time) (uptimeMaps, error) {
	us, ok := s.Store.(model.UptimeStore)
	if !ok {
		return uptimeMaps{}, nil
	}
	h24, err := us.Uptimes(ctx, UptimeShortWindow, now)
	if err != nil {
		return uptimeMaps{}, err
	}
	d7, err := us.Uptimes(ctx, UptimeLongWindow, now)
	if err != nil {
		return uptimeMaps{}, err
	}
	return uptimeMaps{h24: h24, d7: d7}, nil
}

func (m uptimeMaps) viewFor(hid string) *uptimeView {
	v := &uptimeView{}
	if u, ok := m.h24[hid]; ok {
		v.H24 = &u
	}
	if u, ok := m.d7[hid]; ok {
		v.D7 = &u
	}
	if v.H24 == nil && v.D7 == nil {
		return nil
	}
	return v
}

// rttFresh returns a fresh report's max RTT; ok is false when the host has no
// fresh report or its report carried no max.
func rttFresh(f model.HostFacts, now time.Time) (float64, bool) {
	r := f.Resources
	if r == nil || r.RTTMaxMs == nil || now.Sub(r.ObservedAt) > ResourcesFreshFor {
		return 0, false
	}
	return *r.RTTMaxMs, true
}

// diskFreeRatioMin is the lowest free ratio across a host's mounts in a fresh
// report; ok is false when there is none.
func diskFreeRatioMin(f model.HostFacts, now time.Time) (float64, bool) {
	r := f.Resources
	if r == nil || now.Sub(r.ObservedAt) > ResourcesFreshFor {
		return 0, false
	}
	min, ok := 0.0, false
	for _, d := range r.Disk {
		if d.SizeBytes <= 0 {
			continue
		}
		if x := d.FreeRatio(); !ok || x < min {
			min, ok = x, true
		}
	}
	return min, ok
}
