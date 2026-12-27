package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// ProbeDeadline is the context deadline of one probe.Collect. A Collect that
// overruns it is cancelled, counted and logged; the last good report stays in
// use. It is far below the 90 s lease TTL, but the point is not the number: the
// probe runs in its own goroutine, so no probe delays a heartbeat.
const ProbeDeadline = 20 * time.Second

// errProbeOverrun is returned by TickProbe for a Collect that hit its deadline.
var errProbeOverrun = errors.New("probe overran its deadline")

// DefaultLoadavgPath is where TickHeartbeat reads load1 unless overridden.
const DefaultLoadavgPath = "/proc/loadavg"

// Agent is the daemon loop: probe every ProbeEvery, heartbeat every
// HeartbeatEvery, mirror /v1/services every ServicesEvery. A tick error is a
// logged state, never an exit (rule: failure is a state, not a panic).
type Agent struct {
	Hid      string
	StateDir string
	Runner   Runner
	Client   *Client // nil = local-only, nothing published
	Mirror   *Mirror // nil = no mirror
	Probe    func(ctx context.Context) probe.Report
	Now      func() time.Time
	Log      io.Writer

	LoadavgPath    string        // default /proc/loadavg
	PressureDir    string        // default /proc/pressure
	ProbeEvery     time.Duration // default agent.ProbeEvery
	HeartbeatEvery time.Duration // default agent.HeartbeatEvery
	ServicesEvery  time.Duration // default agent.ServicesEvery
	SpendEvery     time.Duration // default agent.SpendEvery; negative disables the collector
	ProbeDeadline  time.Duration // default agent.ProbeDeadline; per probe.Collect
	BootIDPath     string        // default DefaultBootIDPath (generation)

	probeInFlight atomic.Bool  // at most one Collect runs at a time
	probeOverruns atomic.Int64 // Collects that hit their deadline
	probeSkips    atomic.Int64 // probe ticks that found a Collect still running

	logMu    sync.Mutex
	mu       sync.Mutex
	last     probe.Report
	haveLast bool

	ctlMu sync.Mutex
	ctl   ControllerStatus // controller liveness as this agent sees it

	genOnce sync.Once
	gen     Generation
}

// generation returns this process's Generation, fixed at the first call: the
// boot id read once (empty when unreadable or not boot-id shaped) and the
// clock at that moment as AgentStart.
func (a *Agent) generation() Generation {
	a.genOnce.Do(func() {
		path := a.BootIDPath
		if path == "" {
			path = DefaultBootIDPath
		}
		a.gen.AgentStart = a.now().UTC()
		if b, err := os.ReadFile(path); err == nil {
			if id := strings.TrimSpace(string(b)); ValidBootID(id) {
				a.gen.BootID = id
			}
		}
	})
	return a.gen
}

// ValidBootID reports whether s is shaped like a kernel boot id: 1..64 bytes
// of lowercase hex and dashes.
func ValidBootID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && c != '-' {
			return false
		}
	}
	return true
}

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// hostTag maps tailscale status --self --json to the host tag: agent-host
// or mobile; anything else, and any error, is "unknown".
func (a *Agent) hostTag(ctx context.Context) string {
	out, err := a.Runner.Run(ctx, "tailscale", "status", "--self", "--json")
	if err != nil {
		return "unknown"
	}
	var st struct {
		Self struct {
			Tags []string `json:"Tags"`
		} `json:"Self"`
	}
	if json.Unmarshal(out, &st) != nil {
		return "unknown"
	}
	tag := "unknown"
	for _, t := range st.Self.Tags {
		switch t {
		case "tag:agent-host":
			return "agent-host"
		case "tag:mobile":
			tag = "mobile"
		}
	}
	return tag
}

// writeAtomic writes v as indented JSON to <StateDir>/<name> via temp+rename.
func (a *Agent) writeAtomic(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", name, err)
	}
	if err := os.MkdirAll(a.StateDir, 0o755); err != nil {
		return fmt.Errorf("state dir: %w", err)
	}
	tmp, err := os.CreateTemp(a.StateDir, "."+name+".tmp-*")
	if err != nil {
		return fmt.Errorf("temp %s: %w", name, err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close %s: %w", name, err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("chmod %s: %w", name, err)
	}
	if err := os.Rename(tmpName, filepath.Join(a.StateDir, name)); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename %s: %w", name, err)
	}
	return nil
}

// ProbeStats reports how many Collects overran their deadline and how many
// probe ticks were skipped because a Collect was still running.
func (a *Agent) ProbeStats() (overruns, skips int64) {
	return a.probeOverruns.Load(), a.probeSkips.Load()
}

// TickProbe collects a probe report, writes host-report.json, and publishes
// it when a Client is set. The file is written regardless of the publish result.
// The Collect runs under ProbeDeadline: one that overruns is cancelled, counted
// and logged once, its report is discarded (a half-finished reading is not a
// reading) and the last good report stays what the heartbeat serves. Run calls
// this from the probe goroutine, never from the heartbeat loop.
func (a *Agent) TickProbe(ctx context.Context) (HostReport, error) {
	deadline := orDefault(a.ProbeDeadline, ProbeDeadline)
	pctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	const (
		running = iota
		done
		overran
	)
	// markOverrun records the overrun exactly once, from whichever of the deadline
	// callback and the return path gets there first. A parent cancelled by
	// shutdown is not an overrun.
	var counted atomic.Bool
	markOverrun := func() {
		if ctx.Err() == nil && counted.CompareAndSwap(false, true) {
			n := a.probeOverruns.Add(1)
			a.logTick("probe", fmt.Errorf("overran %s deadline, cancelled; last good report kept (overruns=%d)", deadline, n))
		}
	}
	// The count is taken when the deadline fires, not when Collect gets around to
	// returning: a Collect that ignores its context is still counted on time.
	stop := context.AfterFunc(pctx, markOverrun)
	rep := a.Probe(pctx)
	stop()
	if pctx.Err() != nil && ctx.Err() == nil {
		markOverrun()
		return HostReport{}, errProbeOverrun
	}
	hr := HostReport{Schema: SchemaHost, Hid: a.Hid, Tag: a.hostTag(ctx), Report: rep}
	a.mu.Lock()
	a.last, a.haveLast = rep, true
	a.mu.Unlock()
	if err := a.writeAtomic("host-report.json", hr); err != nil {
		return hr, err
	}
	if a.Client != nil {
		return hr, a.Client.PutHost(ctx, hr)
	}
	return hr, nil
}

// startProbe runs one TickProbe in its own goroutine unless one is already in
// flight; the skipped tick is counted and logged. It never blocks. first, when
// non-nil, receives one value after a successful probe.
func (a *Agent) startProbe(ctx context.Context, wg *sync.WaitGroup, first chan<- struct{}) {
	if !a.probeInFlight.CompareAndSwap(false, true) {
		n := a.probeSkips.Add(1)
		a.logTick("probe", fmt.Errorf("skipped: previous collect still running (skips=%d)", n))
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer a.probeInFlight.Store(false)
		_, err := a.TickProbe(ctx)
		if !errors.Is(err, errProbeOverrun) { // the overrun was logged when the deadline fired
			a.logTick("probe", err)
		}
		if err == nil && first != nil {
			select {
			case first <- struct{}{}:
			default:
			}
		}
	}()
}

func (a *Agent) load1() (float64, error) {
	p := a.LoadavgPath
	if p == "" {
		p = DefaultLoadavgPath
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, fmt.Errorf("empty %s", p)
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, fmt.Errorf("parse load1 %q: %w", f[0], err)
	}
	return v, nil
}

// DefaultPressureDir is where TickHeartbeat reads PSI unless overridden.
const DefaultPressureDir = "/proc/pressure"

// psiSome returns the avg10 and avg60 of the "some" line of one PSI file
// ("some avg10=1.23 avg60=4.56 avg300=7.89 total=123"). ok is false when the
// file is unreadable or has no parsable "some" line.
func psiSome(path string) (avg10, avg60 float64, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "some" {
			continue
		}
		got := 0
		for _, kv := range f[1:] {
			k, v, found := strings.Cut(kv, "=")
			if !found {
				continue
			}
			x, err := strconv.ParseFloat(v, 64)
			if err != nil || x < 0 || x > 100 {
				continue
			}
			switch k {
			case "avg10":
				avg10 = x
				got |= 1
			case "avg60":
				avg60 = x
				got |= 2
			}
		}
		return avg10, avg60, got == 3
	}
	return 0, 0, false
}

// pressure reads the cpu, memory and io PSI files. It returns nil when none
// could be read, so a kernel without PSI reports nothing rather than zeros.
func (a *Agent) pressure() *Pressure {
	dir := a.PressureDir
	if dir == "" {
		dir = DefaultPressureDir
	}
	p := &Pressure{}
	read := false
	if a10, a60, ok := psiSome(filepath.Join(dir, "cpu")); ok {
		p.CPUSomeAvg10, p.CPUSomeAvg60 = &a10, &a60
		read = true
	}
	if a10, _, ok := psiSome(filepath.Join(dir, "memory")); ok {
		p.MemSomeAvg10 = &a10
		read = true
	}
	if a10, _, ok := psiSome(filepath.Join(dir, "io")); ok {
		p.IOSomeAvg10 = &a10
		read = true
	}
	if !read {
		return nil
	}
	return p
}

// TickHeartbeat builds the heartbeat from the live unit list and the last
// probe report, writes heartbeat.json, and posts it when a Client is set.
// When ListUnits fails the heartbeat is still written (Units empty) but is NOT
// posted: an empty list would assert that nothing is running, which is unknown.
func (a *Agent) TickHeartbeat(ctx context.Context) (Heartbeat, error) {
	gen := a.generation()
	hb := Heartbeat{Schema: SchemaHeartbeat, Hid: a.Hid, At: a.now().UTC(), Units: []UnitState{}, Generation: &gen}
	units, unitsErr := ListUnits(ctx, a.Runner)
	if unitsErr == nil && units != nil {
		hb.Units = units
		usage, err := ListFinalUsage(ctx, a.Runner, units)
		if err != nil {
			a.logTick("accounting", err)
		} else {
			hb.Usage = usage
			receipts, readErr := accounting.ReadReceipts(filepath.Join(a.StateDir, "job-exits"))
			if readErr != nil {
				a.logTick("job-exits", readErr)
			} else {
				final := map[string]FinalUsage{}
				for _, u := range usage {
					final[u.PlacementID] = u
				}
				// A job scope still listed failed says why it ended (Result
				// "timeout" = max_runtime_s); the receipt carries it so the
				// controller can record end_reason. Ours only, never foreign.
				failed := map[string]string{}
				for _, u := range units {
					if !u.Foreign && u.Result != "" {
						failed[u.Unit] = u.Result
					}
				}
				for _, receipt := range receipts {
					if len(hb.JobExits) >= MaxJobExits {
						break // the rest go on later heartbeats
					}
					receipt.ScopeResult = failed[receipt.Unit]
					if u, ok := final[receipt.PlacementID]; ok && u.Unit == receipt.Unit {
						receipt.CPUSeconds = u.CPUSeconds
						receipt.PeakRSSBytes = u.PeakRSSBytes
						receipt.IOBytes = u.IOBytes
						hb.JobExits = append(hb.JobExits, receipt)
					} else if a.now().Sub(receipt.EndedAt) >= ReceiptUsageWait {
						// Usage never came (the slice is gone, or a unit is still
						// listed): send the receipt without it rather than hold it
						// forever. Observed: a receipt from 2:30 AM
						// PST was still on disk at 8:33 PM PST.
						hb.JobExits = append(hb.JobExits, receipt)
					}
				}
			}
		}
	}
	a.mu.Lock()
	if a.haveLast {
		hb.Seats = a.last.Seats
	} else {
		hb.Seats = probe.Seats{State: probe.StateUnknown, Reason: "no probe report yet"}
	}
	a.mu.Unlock()
	hb.NProc = hb.Seats.NProc
	// A load1 read failure leaves 0 and is reported only if nothing else failed.
	load, loadErr := a.load1()
	hb.Load1 = load
	hb.Pressure = a.pressure()
	if err := a.writeAtomic("heartbeat.json", hb); err != nil {
		return hb, err
	}
	if unitsErr != nil {
		return hb, fmt.Errorf("list units: %w", unitsErr)
	}
	if a.Client != nil {
		acknowledged, err := a.Client.HeartbeatReceipts(ctx, hb)
		a.noteController(err, a.now())
		if err != nil {
			return hb, err
		}
		acked := map[string]bool{}
		for _, id := range acknowledged {
			acked[id] = true
		}
		for _, receipt := range hb.JobExits {
			if !acked[receipt.PlacementID] {
				continue
			}
			if err := os.Remove(filepath.Join(a.StateDir, "job-exits", receipt.PlacementID+".json")); err != nil {
				a.logTick("job-exit-ack", err)
			}
		}
	}
	if loadErr != nil {
		return hb, fmt.Errorf("load1: %w", loadErr)
	}
	return hb, nil
}

// TickServices mirrors /v1/services; a no-op without a Client and Mirror.
func (a *Agent) TickServices(ctx context.Context) (MirrorState, error) {
	if a.Client == nil || a.Mirror == nil {
		return MirrorState{}, nil
	}
	svc, status, err := a.Client.GetServices(ctx)
	return a.Mirror.Apply(svc, status, err)
}

func (a *Agent) logTick(name string, err error) {
	if a.Log == nil {
		return
	}
	a.logMu.Lock() // the spend collector logs from its own goroutine
	defer a.logMu.Unlock()
	if err != nil {
		fmt.Fprintf(a.Log, "tick %s err=%s\n", name, err.Error())
		return
	}
	fmt.Fprintf(a.Log, "tick %s ok\n", name)
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// probeStopWait bounds how long Run waits at shutdown for a probe goroutine
// that ignores its cancelled context.
const probeStopWait = 5 * time.Second

// Run ticks until ctx ends and returns ctx.Err(). Tick errors are logged only.
// The probe runs in its own goroutine (startProbe); the heartbeat and services
// ticks never wait on it. The first successful probe triggers one extra
// heartbeat so the controller learns the seat count and nproc without waiting
// for the next interval.
func (a *Agent) Run(ctx context.Context) error {
	var probes sync.WaitGroup
	firstProbe := make(chan struct{}, 1)
	defer func() {
		idle := make(chan struct{})
		go func() { probes.Wait(); close(idle) }()
		select {
		case <-idle:
		case <-time.After(probeStopWait):
		}
	}()
	tick := func(name string) {
		var err error
		switch name {
		case "heartbeat":
			_, err = a.TickHeartbeat(ctx)
		case "services":
			_, err = a.TickServices(ctx)
		}
		a.logTick(name, err)
	}
	a.startProbe(ctx, &probes, firstProbe)
	for _, n := range []string{"heartbeat", "services"} {
		tick(n)
	}
	pt := time.NewTicker(orDefault(a.ProbeEvery, ProbeEvery))
	ht := time.NewTicker(orDefault(a.HeartbeatEvery, HeartbeatEvery))
	st := time.NewTicker(orDefault(a.ServicesEvery, ServicesEvery))
	defer pt.Stop()
	defer ht.Stop()
	defer st.Stop()
	if a.Client != nil && a.SpendEvery >= 0 {
		// Own goroutine: a slow controller or many reports must never delay a
		// heartbeat (lease TTL 90 s). The first pass waits one interval; a restart
		// resumes from the sent records, so nothing is lost or repeated.
		done := make(chan struct{})
		defer func() { <-done }()
		spendCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			defer close(done)
			t := time.NewTicker(orDefault(a.SpendEvery, SpendEvery))
			defer t.Stop()
			for {
				select {
				case <-spendCtx.Done():
					return
				case <-t.C:
					_, err := a.TickSpend(spendCtx)
					a.logTick("spend", err)
				}
			}
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pt.C:
			a.startProbe(ctx, &probes, nil)
		case <-firstProbe:
			tick("heartbeat")
		case <-ht.C:
			tick("heartbeat")
		case <-st.C:
			tick("services")
		}
	}
}
