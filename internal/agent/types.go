// Package agent is fleet-host-agent: the per-host daemon that publishes the
// probe report, heartbeats its live units to the controller, mirrors
// /v1/services to /run/fleet/services.json and launches placed work in
// systemd user scopes.
//
// Nothing here reads a secret value. Credentials the controller or a job
// needs arrive as op:// references and are resolved by the launcher into a
// child environment only (Identity section of the standard).
package agent

import (
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// Schemas carried on the wire. The controller rejects any other value.
const (
	SchemaHeartbeat = "fleet.heartbeat.v1"
	SchemaHost      = "fleet.hosts.v1"
	SchemaServices  = "fleet.services.v1"
	SchemaLaunch    = "fleet.launch.v1"
)

// Flag is the feature flag name; only the exact value "1" enables anything.
const Flag = "FCP_MULTIHOST"

// Unit kinds and name prefixes. A unit is "<kind>-<placement id>.scope".
const (
	KindAgent = "agent"
	KindJob   = "job"
)

// Defaults from the standard (Memory section). Bytes, not GiB.
const (
	DefaultMemoryMax  int64 = 12 << 30
	DefaultMemoryHigh int64 = 10 << 30
	DefaultTasksMax         = 4096
	DefaultSlice            = "agent.slice"
	JobCPUWeight            = 50
	JobIOWeight             = 50
)

// Scope ceilings. ScopeRuntimeMax is the hard backstop on every placed
// scope: the standard's 12 h session wall clock plus 30 min of grace, so the
// controller's renewable soft deadline (a stop) always fires first.
const (
	ScopeRuntimeMax  = 12*time.Hour + 30*time.Minute
	ScopeTimeoutStop = 60 * time.Second
	// AgentRuntimeCeiling is the largest runtime_max_s an agent spec may
	// carry: a controller enforcing session deadlines launches agents with it,
	// so a renewed deadline has room and the controller's stop, not the scope,
	// ends the session. Without enforcement agents keep ScopeRuntimeMax.
	AgentRuntimeCeiling = 72 * time.Hour
)

// CgroupObs is one pane pid's cgroup read right after launch. Verdict is
// under (inside the placement slice), escaped (running outside it) or unread.
type CgroupObs struct {
	Pid     int    `json:"pid"`
	Path    string `json:"path,omitempty"`
	Verdict string `json:"verdict"`
}

// Cadences (standard "Network layer").
const (
	HeartbeatEvery = 30 * time.Second
	ProbeEvery     = 60 * time.Second
	ServicesEvery  = 60 * time.Second
	LeaseTTL       = 90 * time.Second
	// ReceiptUsageWait: a job-exit receipt waits this long for its final slice
	// usage, then goes without it.
	ReceiptUsageWait = 2 * time.Minute
	// MaxJobExits caps the receipts one heartbeat carries; the controller
	// refuses a heartbeat with more (400), which would stop lease renewal.
	MaxJobExits = 64
)

// LaunchSpec is what the controller sends on stdin to `fleet-host-agent launch`
// (one bounded JSON document). Env values are plain strings or op://
// references; a value that looks like a credential is refused by Validate.
type LaunchSpec struct {
	ArtifactURL     *string           `json:"artifact_url,omitempty"`
	Schema          string            `json:"schema"`
	Kind            string            `json:"kind"` // agent | job
	PlacementID     string            `json:"placement_id"`
	Cmd             []string          `json:"cmd"`
	Cwd             string            `json:"cwd,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	MemoryMaxBytes  int64             `json:"memory_max_bytes,omitempty"`
	MemoryHighBytes int64             `json:"memory_high_bytes,omitempty"`
	TasksMax        int               `json:"tasks_max,omitempty"`
	Slice           string            `json:"slice,omitempty"`
	StateDir        string            `json:"state_dir,omitempty"`
	// SpendBinding (additive) names the native provider session whose dollars
	// belong to this placement. The agent records it and exports the report file
	// path to the child; see spend.go. An older agent refuses a spec carrying it.
	SpendBinding *accounting.Binding `json:"spend_binding,omitempty"`
	// RuntimeMaxS (additive) is a job's declared runtime ceiling: the
	// launch scope's RuntimeMaxSec becomes this instead of ScopeRuntimeMax.
	// A job: MinRuntimeMaxS..ScopeRuntimeMax seconds. An agent (sent only
	// by a controller enforcing session deadlines): MinRuntimeMaxS..
	// AgentRuntimeCeiling. An older agent refuses a spec carrying it (strict
	// decode, or "for a job only"), so a ceiling is never dropped.
	RuntimeMaxS int `json:"runtime_max_s,omitempty"`
	// GateRepo and GateHead (additive, job only, both or neither) make
	// job-exec run Cmd in a throwaway clone of GateRepo at GateHead and write
	// an hg-land --local-gate log. An older agent refuses a spec carrying them
	// (strict decode), so a gate never silently runs in the wrong tree.
	GateRepo string `json:"gate_repo,omitempty"`
	GateHead string `json:"gate_head,omitempty"`
	// OpSABin is the absolute op-sa path the launch preflight resolved;
	// never on the wire. Empty means the bare name.
	OpSABin string `json:"-"`
	// Path is the PATH the launch child gets when Env sets none
	// (jobpath.go); filled by the launch subcommand, never on the wire. Empty
	// leaves the inherited PATH alone.
	Path string `json:"-"`
}

// MinRuntimeMaxS is the smallest declared runtime ceiling.
const MinRuntimeMaxS = 60

// scopeRuntimeMax is the RuntimeMaxSec of the launch scope.
func (s LaunchSpec) scopeRuntimeMax() time.Duration {
	if s.RuntimeMaxS > 0 {
		return time.Duration(s.RuntimeMaxS) * time.Second
	}
	return ScopeRuntimeMax
}

// Unit returns the systemd unit name for the spec: "<kind>-<placement_id>.scope".
func (s LaunchSpec) Unit() string { return s.Kind + "-" + s.PlacementID + ".scope" }

// TmuxSession returns the tmux session name (the unit without ".scope").
func (s LaunchSpec) TmuxSession() string { return s.Kind + "-" + s.PlacementID }

// PlacementSlice is the per-placement slice under the parent slice (Slice or
// DefaultSlice): "agents-agent_p_0001.slice". tmux 3.7 with systemd support
// moves every pane into its own tmux-spawn-*.scope beside the launch scope
// (Observed), so a cap on the scope binds only the
// tmux server; a cap on a slice that holds both binds the whole placement,
// and stopping the slice stops panes and server together. Dashes become
// underscores because a dash in a slice name is a hierarchy separator.
func (s LaunchSpec) PlacementSlice() string {
	parent := s.Slice
	if parent == "" {
		parent = DefaultSlice
	}
	return strings.TrimSuffix(parent, ".slice") + "-" + s.Kind + "_" + strings.ReplaceAll(s.PlacementID, "-", "_") + ".slice"
}

// LaunchResult is the launch reply on stdout. State is one of started,
// refused (spec invalid, nothing run), failed (systemd-run ran and failed) or
// unknown (systemd-run succeeded but the scope state could not be read: the
// controller keeps the placement in START_UNKNOWN).
type LaunchResult struct {
	Schema    string    `json:"schema"`
	Unit      string    `json:"unit"`
	Slice     string    `json:"slice,omitempty"` // the per-placement slice that caps and stops the whole tree
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	Pids      []int     `json:"pids,omitempty"`       // cgroup.procs at launch; may be empty when the scope exited at once
	Argv      []string  `json:"argv,omitempty"`       // the exact systemd-run argv, for the evidence log
	SliceArgv []string  `json:"slice_argv,omitempty"` // the systemctl set-property argv run first
	// Cgroups is each pane pid's cgroup at t=0; an escaped pid turns a
	// started launch into unknown with a cgroup-escape reason.
	Cgroups []CgroupObs `json:"cgroups,omitempty"`
}

// UnitState is one live or exited placed unit as the agent sees it.
type UnitState struct {
	Unit        string `json:"unit"`
	Kind        string `json:"kind"`
	PlacementID string `json:"placement_id"`
	Active      bool   `json:"active"`
	SubState    string `json:"sub_state,omitempty"`
	Pids        int    `json:"pids"`
	ExitCode    *int   `json:"exit_code,omitempty"` // known only for a unit that has exited and is still loaded
	Slice       string `json:"slice,omitempty"`     // the unit's slice as systemd reports it; empty when unread
	Result      string `json:"result,omitempty"`    // systemd Result of a failed scope ("timeout", "oom-kill"); empty otherwise
	Foreign     bool   `json:"foreign,omitempty"`   // matches the agent-*/job-* glob but is not under its placement slice: not ours (hg-claude-launch's agent-agent-nosession-*.scope in agent.slice, measured studio-host 2026-11-07)
}

// Heartbeat is sent every HeartbeatEvery: the controller renews
// only the (hid, slot, epoch, unit) rows that match; the agent never asserts a
// lease, it reports units.
type Heartbeat struct {
	JobExits []accounting.ExitReceipt `json:"job_exits,omitempty"`
	Schema   string                   `json:"schema"`
	Hid      string                   `json:"hid"`
	At       time.Time                `json:"at"`
	Units    []UnitState              `json:"units"`
	Seats    probe.Seats              `json:"seats"`
	Load1    float64                  `json:"load1"`
	NProc    int                      `json:"nproc"`
	Usage    []FinalUsage             `json:"usage,omitempty"`
	// Pressure is the /proc/pressure reading taken with this heartbeat; nil
	// when no pressure file could be read (the controller then stores "not
	// read", never zero).
	Pressure *Pressure `json:"pressure,omitempty"`
	// Generation names this agent process and the kernel boot it runs under
	//. The controller compares it across heartbeats to tell a
	// host reboot from an agent restart; it is observe-only and settles
	// nothing. Nil from an agent built before slice 3.
	Generation *Generation `json:"generation,omitempty"`
}

// Generation is one agent process's identity: the kernel boot id and the time
// this process built its first heartbeat. BootID is empty when the boot id
// file could not be read.
type Generation struct {
	BootID     string    `json:"boot_id,omitempty"`
	AgentStart time.Time `json:"agent_start"`
}

// DefaultBootIDPath is the kernel's per-boot random id.
const DefaultBootIDPath = "/proc/sys/kernel/random/boot_id"

// Pressure is the host's PSI "some" averages (percent of wall time some task
// was stalled). A nil field was not read; it is never reported as 0.
type Pressure struct {
	CPUSomeAvg10 *float64 `json:"cpu_some_avg10"`
	CPUSomeAvg60 *float64 `json:"cpu_some_avg60"`
	MemSomeAvg10 *float64 `json:"mem_some_avg10"`
	IOSomeAvg10  *float64 `json:"io_some_avg10"`
}

// FinalUsage is a retained, empty placement slice's cumulative accounting.
// It is never emitted from an active workload or from a foreign slice.
// Missing systemd counters remain null, including on systems without accounting.
type FinalUsage struct {
	PlacementID  string   `json:"placement_id"`
	Unit         string   `json:"unit"`
	Slice        string   `json:"slice"`
	CPUSeconds   *float64 `json:"cpu_s"`
	PeakRSSBytes *int64   `json:"peak_rss_bytes"`
	IOBytes      *int64   `json:"io_bytes"`
}

// HostReport is PUT to /v1/hosts/{hid} every ProbeEvery.
type HostReport struct {
	Schema string       `json:"schema"`
	Hid    string       `json:"hid"`
	Tag    string       `json:"tag"` // agent-host | mobile, from tailscale status --self
	Report probe.Report `json:"report"`
}

// Services is the /v1/services body.
// A 503 carries schema and null generated_at/services; the mirror then keeps
// its last good copy and records stale_since.
type Services struct {
	Schema      string         `json:"schema"`
	GeneratedAt *time.Time     `json:"generated_at"`
	Services    map[string]any `json:"services"`
}

// MirrorState is what the agent records beside the mirrored file.
type MirrorState struct {
	LastGoodAt        *time.Time `json:"last_good_at"`
	ServicesStaleFrom *time.Time `json:"services_stale_since"`
	LastStatus        int        `json:"last_status"`
	LastError         string     `json:"last_error,omitempty"`
}
