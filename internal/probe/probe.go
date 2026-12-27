package probe

import (
	"context"
	"os"
	"strings"
	"time"
)

// Options tune one collection.
type Options struct {
	// PingPeer is the MagicDNS name or IP of the nearest alwayson host used by
	// the net collector. Empty disables the active ping.
	PingPeer string
	// SeatBytes overrides DefaultSeatBytes.
	SeatBytes int64
	// Now supplies the timestamp (tests pass a fixed clock).
	Now func() time.Time
	// Hostname overrides os.Hostname (fixtures).
	Hostname string
	// Iperf3Interval is the minimum time between live iperf3 runs against
	// PingPeer; the cached result is re-published in between. Zero disables the
	// measurement (state=skipped). The standard's cadence is DefaultIperf3Interval.
	Iperf3Interval time.Duration
	// Iperf3State is the cache file (see DefaultIperf3StatePath). Empty skips
	// the measurement: without a cache the 60 s probe tick would run it every time.
	Iperf3State string
	// DeployScriptsDir is the fleet scripts deploy checkout (see
	// DefaultDeployScriptsDir). Empty turns the deploy.* facts off. Tests and
	// --root runs point it at a fixture path.
	DeployScriptsDir string
	// DeployTimer overrides DefaultDeployTimer.
	DeployTimer string
	// Getenv reads the environment for the desktop and Claude-slot facts
	// (HOME, XDG_STATE_HOME, HG_HOST_SORT_STATE, HG_CLAUDE_FORCE_MARKER,
	// CLAUDE_CONFIG_DIR). Nil means os.Getenv.
	Getenv func(string) string
	// UID is the owner whose processes the compositor scan counts; nil means
	// os.Getuid().
	UID *int
	// ClaudeAuthCache is the file that keeps the last `claude auth status`
	// outcome (hash only, 0600) across probe processes; empty keeps it in
	// memory only. See DefaultClaudeAuthCachePath.
	ClaudeAuthCache string
	// ServicesPath is the agent's mirror of /v1/services (fleet.services.v1).
	// The storage collector reads the Garage endpoints from it to decide st.obj;
	// empty leaves st.obj out and sets no st.obj_* fact.
	ServicesPath string
	// Site is this host's site name for the mirror's endpoint rule (a client uses
	// the endpoint whose serves_sites contains its site). A host that runs an
	// endpoint needs none.
	Site string
	// HotProcAge and HotProcCPUPct are the hotproc.* thresholds: a process older
	// than HotProcAge whose lifetime-average CPU is above HotProcCPUPct (percent
	// of one CPU) counts. Zero means DefaultHotProcAge and DefaultHotProcCPUPct.
	HotProcAge    time.Duration
	HotProcCPUPct float64
	// HotProcYoungAge, HotProcYoungCPUPct and HotProcYoungMatch are the short
	// window (hotproc.young_*): a process at least HotProcYoungAge old and
	// younger than HotProcAge, above HotProcYoungCPUPct, whose comm or argv0
	// contains one of the comma-separated HotProcYoungMatch words ("*" = any).
	// Zero or empty means DefaultHotProcYoung*; a negative age turns it off.
	HotProcYoungAge    time.Duration
	HotProcYoungCPUPct float64
	HotProcYoungMatch  string
	// HotProcDeadline bounds the /proc scan (default 5 s) and HotProcMaxPids the
	// number of pids it will read (default 20000); an overrun publishes
	// hotproc.state=error with a reason, never a partial count.
	HotProcDeadline time.Duration
	HotProcMaxPids  int
	// HotProcSelfPID is the pid whose ancestry is excluded; nil means os.Getpid().
	HotProcSelfPID *int
	// GitSync tunes the gitsync.* facts (gitsync.go); it runs only against the
	// live host source.
	GitSync GitSyncOptions
	// CodexWall tunes the codexwall.* facts (codexwall.go); like gitsync it runs
	// only against the live host source and never off the probe tick.
	CodexWall CodexWallOptions
	// ToolDirs overrides the directories searched for the agent CLIs
	// (toolcaps.go); nil means $HOME/.local/bin, $PATH, /usr/local/bin, /usr/bin.
	ToolDirs []string
	// ToolCapsCache is the file that keeps the last --version/--help result per
	// tool across probe processes; empty keeps it in memory only. See
	// DefaultToolCapsCachePath.
	ToolCapsCache string
}

// Collect runs every collector against src and returns the report. A collector
// that cannot answer yields an unknown label; Collect itself never fails.
func Collect(ctx context.Context, src Source, o Options) Report {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	host := o.Hostname
	if host == "" {
		if b, err := src.ReadFile("/etc/hostname"); err == nil && strings.TrimSpace(string(b)) != "" {
			host = strings.TrimSpace(string(b))
		} else if h, err := os.Hostname(); err == nil {
			host = h
		}
	}
	seatBytes := o.SeatBytes
	if seatBytes <= 0 {
		seatBytes = DefaultSeatBytes
	}
	r := Report{Schema: Schema, Host: host, ObservedAt: now().UTC(), Facts: map[string]string{}}
	r.Labels = []Label{
		collectCPU(ctx, src, r.Facts),
		collectMem(ctx, src, r.Facts),
		collectGPU(ctx, src, r.Facts),
		collectHostClass(ctx, src, r.Facts),
		collectNet(ctx, src, o.PingPeer, r.Facts),
		collectStorage(ctx, src, o, r.Facts, r.ObservedAt),
	}
	// iperf3 adds facts (and evidence on an observed net label) only; it never
	// changes a label's value or state and never adds to Errors.
	netValue := ""
	for _, l := range r.Labels {
		if l.Axis == AxisNet && l.State == StateObserved {
			netValue = l.Value
		}
	}
	iperfEv := collectIperf3(ctx, src, o, r.ObservedAt, r.Facts, netValue)
	for i := range r.Labels {
		if r.Labels[i].Axis == AxisNet && r.Labels[i].Evidence != nil {
			for k, v := range iperfEv {
				r.Labels[i].Evidence[k] = v
			}
		}
	}
	collectDeploy(ctx, src, o, r.Facts)
	// Desktop and Claude-slot facts add facts only; they never touch a label,
	// the seats or Errors.
	collectDesktopFacts(src, o, r.Facts)
	collectClaudeSlot(ctx, src, o, r.ObservedAt, r.Facts)
	collectHotProc(ctx, src, o, r.ObservedAt, r.Facts)
	collectGitSync(ctx, src, o, r.ObservedAt, r.Facts)
	collectCodexWall(ctx, src, o, r.ObservedAt, r.Facts)
	collectToolCaps(ctx, src, o, r.ObservedAt, r.Facts)
	collectSecretFacts(src, o, r.Facts)
	collectFailedUnits(ctx, src, r.ObservedAt, r.Facts)
	collectSessMem(ctx, src, o, r.ObservedAt, r.Facts)
	collectMemExtra(ctx, src, r.ObservedAt, r.Facts)
	collectDisk(src, r.Facts)
	collectComputeUnit(ctx, src, o, r.Facts)
	collectCloudGuest(src, r.Facts)
	r.Seats = collectSeats(ctx, src, seatBytes)
	for _, l := range r.Labels {
		if l.State == StateUnknown {
			r.Errors = append(r.Errors, l.Axis+": "+l.Reason)
		}
	}
	if r.Seats.State == StateUnknown {
		r.Errors = append(r.Errors, "seats: "+r.Seats.Reason)
	}
	return r
}

// LabelMap renders labels as axis=value pairs, omitting unknowns.
func (r Report) LabelMap() map[string]string {
	m := map[string]string{}
	for _, l := range r.Labels {
		if l.State == StateObserved {
			m[l.Axis] = l.Value
		}
	}
	return m
}
