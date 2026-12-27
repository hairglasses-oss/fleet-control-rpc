package model

import (
	"context"
	"time"
)

// HostStates lists every fleet_hosts.state value (the CHECK constraint), in
// the order GET /v1/hosts renders state_counts.
var HostStates = []string{HostActive, HostDraining, HostMobile, HostOffline, HostUnverified}

// Claude slot sources (claude_slot.source); the probe's vocabulary.
const (
	ClaudeSrcAuthStatus    = "auth_status"
	ClaudeSrcInstallRecord = "install_record"
	ClaudeSrcForceMarker   = "force_marker"
	ClaudeSrcAcctTokenStat = "acct_token_stat"
	ClaudeSrcUnknown       = "unknown"

	// Slot id sources (claude_slot.slot_source); "" exactly when Slot is "".
	SlotSrcConfigDir     = "config_dir"
	SlotSrcInstallRecord = "install_record"
	SlotSrcAcctTokenStat = "acct_token_stat"
)

// ClaudeSlot is the host's Claude account slot as the probe last published
// it. It carries a hash of the account email, never the email.
type ClaudeSlot struct {
	Slot string `json:"slot"`
	// SlotSource says where Slot came from (slot ids differ by surface). ""
	// when Slot is "" or the agent predates the fact.
	SlotSource string    `json:"slot_source,omitempty"`
	AuthMethod string    `json:"auth_method"`
	EmailSHA8  string    `json:"email_sha8"`
	Forced     bool      `json:"forced"`
	Source     string    `json:"source"`
	ObservedAt time.Time `json:"observed_at"`
}

// HostFacts is the validated subset of probe facts the controller keeps per
// host (fleet_hosts.facts_json). A zero field was never reported.
type HostFacts struct {
	// Compositor: niri | hyprland | kwin | gnome | none | unknown.
	Compositor string `json:"compositor,omitempty"`
	// HostMapMtime is the mtime of the niri host-map file as the host last
	// reported it; HostMapAbsent is true when the host reported the file
	// missing (then HostMapMtime is nil). Both zero = never reported.
	HostMapMtime  *time.Time  `json:"host_map_mtime,omitempty"`
	HostMapAbsent bool        `json:"host_map_absent,omitempty"`
	ClaudeSlot    *ClaudeSlot `json:"claude_slot,omitempty"`
	// HotProc is the host's latest hotproc.* report.
	// nil when the latest probe report carried no hotproc.state.
	HotProc *HotProc `json:"hotproc,omitempty"`
	// Resources is the host's latest disk.* and memory/throttle facts. nil when the latest report carried
	// none of them; replaced, never merged.
	Resources   *HostResources `json:"resources,omitempty"`
	ComputeUnit *ComputeUnit   `json:"compute_unit,omitempty"`
}

const (
	ComputeUnitSchema                = "fleet.compute-unit.v1"
	ComputeUnitTierKVMFirecracker    = "tier1-kvm-firecracker"
	ComputeUnitTierCgroupV2Container = "tier2-cgroup-v2-container"
)

type ComputeUnit struct {
	Schema              string    `json:"schema"`
	KVMAvailable        *bool     `json:"kvm_available,omitempty"`
	CgroupIODelegated   *bool     `json:"cgroup_io_delegated,omitempty"`
	ComputeUnitTier     string    `json:"compute_unit_tier,omitempty"`
	ADOTCollectorActive *bool     `json:"adot_collector_active,omitempty"`
	ObservedAt          time.Time `json:"observed_at"`
}

// HostResources is one report's validated disk, memory and throttle facts. A
// nil pointer was not reported (absent, never zero).
type HostResources struct {
	ObservedAt           time.Time   `json:"observed_at"`
	Disk                 []DiskMount `json:"disk,omitempty"`
	MemAvailableMinBytes *int64      `json:"mem_available_min_bytes,omitempty"`
	MemAvailableWindowS  *int64      `json:"mem_available_window_s,omitempty"`
	SwapUsedBytes        *int64      `json:"swap_used_bytes,omitempty"`
	SwapFreeBytes        *int64      `json:"swap_free_bytes,omitempty"`
	ThrottleCount        *int64      `json:"throttle_count,omitempty"`
	ThrottleCPUs         *int64      `json:"throttle_cpus,omitempty"`
	// RTT to the probe's one lan target (`tailscale ping`, net.lan_target);
	// one path per host, not a pairwise matrix. RTTMaxMs counts every pong,
	// RTTAvgMs only direct ones.
	RTTTarget string   `json:"rtt_target,omitempty"`
	RTTAvgMs  *float64 `json:"rtt_avg_ms,omitempty"`
	RTTMaxMs  *float64 `json:"rtt_max_ms,omitempty"`
}

// DiskMount is one filesystem's size and space available to unprivileged
// writers; Name is "root" (/) or "data" (/data).
type DiskMount struct {
	Name       string `json:"name"`
	FSType     string `json:"fstype,omitempty"`
	SizeBytes  int64  `json:"size_bytes"`
	AvailBytes int64  `json:"avail_bytes"`
}

// FreeRatio is AvailBytes / SizeBytes.
func (d DiskMount) FreeRatio() float64 { return float64(d.AvailBytes) / float64(d.SizeBytes) }

// Hot-process states (hotproc.state, plus what the controller makes of it).
const (
	HotProcObserved = "observed"
	HotProcError    = "error"
)

// MaxHotProcTop is how many hotproc.top entries the agent sends at most and
// the controller keeps.
const MaxHotProcTop = 5

// HotProcEntry is one parsed hotproc.top entry. A "-" or unreadable value is a
// nil pointer, never a zero or an empty string.
type HotProcEntry struct {
	Pid    int        `json:"pid"`
	Start  *time.Time `json:"start"`
	CPUPct *int       `json:"cpu_pct"`
	Comm   *string    `json:"comm"`
	Argv0  *string    `json:"argv0"`
	Etimes *int64     `json:"etimes"`
	Cgroup *string    `json:"cgroup"`
	Sigcgt *string    `json:"sigcgt"`
}

// HotProc is the validated hotproc.* group of one probe report. ObservedAt is
// when the controller received that report (the facts carry no time of their
// own). Count and ClosingScopeCount are nil when unknown: an error state, or a
// loginctl read that failed on the host.
type HotProc struct {
	State             string         `json:"state"`
	Reason            string         `json:"reason,omitempty"`
	Count             *int           `json:"count"`
	ClosingScopeCount *int           `json:"closing_scope_count"`
	Top               []HotProcEntry `json:"top"`
	TopUnparsed       int            `json:"top_unparsed,omitempty"`
	// YoungCount and YoungTop are the short window (hotproc.young_*):
	// codex-named processes younger than 24 h spinning above 50% CPU. Nil
	// when the agent sent no (or an invalid) young_count.
	YoungCount       *int           `json:"young_count,omitempty"`
	YoungTop         []HotProcEntry `json:"young_top,omitempty"`
	YoungTopUnparsed int            `json:"young_top_unparsed,omitempty"`
	ObservedAt       time.Time      `json:"observed_at"`
}

// HostFactsReader is the optional store side of HostFacts: a Store that
// implements it lets GET /v1/hosts show compositor, host_map and claude_slot.
type HostFactsReader interface {
	HostFacts(ctx context.Context, hid string) (HostFacts, error)
}

// Uptime is one host's heartbeat coverage over a window: of the
// ExpectedMinutes completed minutes since max(window start, first recorded
// minute), HeardMinutes carried at least one accepted heartbeat.
// .
type Uptime struct {
	WindowS         int64   `json:"window_s"`
	CoveredS        int64   `json:"covered_s"`
	HeardMinutes    int64   `json:"heard_minutes"`
	ExpectedMinutes int64   `json:"expected_minutes"`
	Ratio           float64 `json:"ratio"`
}

// UptimeStore is the optional store side of heartbeat uptime.
type UptimeStore interface {
	RecordUptime(ctx context.Context, hid string, now time.Time) error
	Uptimes(ctx context.Context, window time.Duration, now time.Time) (map[string]Uptime, error)
}
