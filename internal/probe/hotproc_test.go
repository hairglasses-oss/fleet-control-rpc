package probe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var hotNow = time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)

const (
	hotUptimeTicks = 20_000_000 // 200000 s
	hotHour        = 360_000    // ticks in one hour
)

// hotSrc is a FixtureSource whose loginctl answers come from a table.
type hotSrc struct {
	FixtureSource
	mu     sync.Mutex
	states map[string]string // session number -> State; missing = command fails
	calls  []string
}

func (h *hotSrc) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, name+" "+strings.Join(args, " "))
	if name != "loginctl" || len(args) < 2 || args[0] != "show-session" {
		return nil, errors.New("unexpected command")
	}
	st, ok := h.states[args[1]]
	if !ok {
		return nil, errors.New("loginctl failed")
	}
	return []byte(st + "\n"), nil
}

type hotSpec struct {
	pid      int
	ppid     int
	comm     string
	ageTicks int64
	cpuTicks int64
	cmdline  string // NUL separated as in /proc
	cgroup   string
	sigcgt   string
}

func hotFixture(t *testing.T, specs ...hotSpec) string {
	t.Helper()
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "proc/uptime"), "200000.00 100000.00\n")
	for _, s := range specs {
		dir := filepath.Join(root, "proc", fmt.Sprint(s.pid))
		ppid := s.ppid
		if ppid == 0 {
			ppid = 1
		}
		f := make([]string, 20)
		for i := range f {
			f[i] = "0"
		}
		f[0], f[1] = "S", fmt.Sprint(ppid)
		f[11], f[12] = fmt.Sprint(s.cpuTicks), "0"
		f[19] = fmt.Sprint(hotUptimeTicks - s.ageTicks)
		mustWrite(t, filepath.Join(dir, "stat"), fmt.Sprintf("%d (%s) %s\n", s.pid, s.comm, strings.Join(f, " ")))
		mustWrite(t, filepath.Join(dir, "cmdline"), s.cmdline)
		cg := s.cgroup
		if cg == "" {
			cg = "/user.slice/user-1000.slice/user@1000.service/app.slice/x.service"
		}
		mustWrite(t, filepath.Join(dir, "cgroup"), "0::"+cg+"\n")
		sc := s.sigcgt
		if sc == "" {
			sc = "0000000000000000"
		}
		mustWrite(t, filepath.Join(dir, "status"), "Name:\t"+s.comm+"\nSigCgt:\t"+sc+"\nSigIgn:\t0000000000000000\n")
	}
	return root
}

func hotRun(t *testing.T, src Source, o Options) map[string]string {
	t.Helper()
	f := map[string]string{}
	if o.HotProcSelfPID == nil {
		pid := 9000
		o.HotProcSelfPID = &pid
	}
	collectHotProc(context.Background(), src, o, hotNow, f)
	return f
}

const (
	age48h = 48 * hotHour
	age1h  = hotHour
)

// cpu ticks for a percentage of a 48 h lifetime.
func pctOf48h(p int64) int64 { return age48h * p / 100 }

func TestHotProcCounts(t *testing.T) {
	root := hotFixture(t,
		hotSpec{pid: 100, comm: "spin", ageTicks: age48h, cpuTicks: pctOf48h(20), cmdline: "/usr/bin/spin\x00--password=hunter2\x00--token\x00s3cr3t\x00", sigcgt: "0000000000004002"},
		hotSpec{
			pid: 101, comm: "loop.sh", ageTicks: age48h, cpuTicks: pctOf48h(40), cmdline: "/bin/bash\x00/home/x/private-plan.sh\x00",
			cgroup: "/user.slice/user-1000.slice/session-3.scope",
		},
		hotSpec{
			pid: 102, comm: "worker", ageTicks: age48h, cpuTicks: pctOf48h(15), cmdline: "worker\x00",
			cgroup: "/user.slice/user-1000.slice/session-4.scope",
		},
		hotSpec{pid: 103, comm: "young", ageTicks: age1h, cpuTicks: age1h * 83 / 100, cmdline: "young\x00"}, // hot but young
		hotSpec{pid: 104, comm: "idle", ageTicks: age48h, cpuTicks: pctOf48h(1), cmdline: "idle\x00"},       // old but idle
	)
	// An unreadable stat file: a directory where the file should be.
	if err := os.MkdirAll(filepath.Join(root, "proc/105/stat"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A garbage stat file.
	mustWrite(t, filepath.Join(root, "proc/106/stat"), "not a stat line\n")
	src := &hotSrc{FixtureSource: FixtureSource{Dir: root}, states: map[string]string{"3": "closing", "4": "active"}}
	f := hotRun(t, src, Options{})

	start := hotNow.Add(-48 * time.Hour).Format(time.RFC3339)
	wantTop := strings.Join([]string{
		"pid=101 start=" + start + " cpu_pct=40 comm=loop.sh argv0=bash etimes=172800 cgroup=/user.slice/user-1000.slice/session-3.scope sigcgt=0000000000000000",
		"pid=100 start=" + start + " cpu_pct=20 comm=spin argv0=spin etimes=172800 cgroup=/user.slice/user-1000.slice/user@1000.service/app.slice/x.service sigcgt=0000000000004002",
		"pid=102 start=" + start + " cpu_pct=15 comm=worker argv0=worker etimes=172800 cgroup=/user.slice/user-1000.slice/session-4.scope sigcgt=0000000000000000",
	}, ";")
	wantFacts(t, f, map[string]string{
		"hotproc.state": "observed", "hotproc.count": "3", "hotproc.closing_scope_count": "1", "hotproc.top": wantTop,
		"hotproc.young_count": "0", // pid 103 is hot and young but its name is not codex
	})
	for k, v := range f {
		for _, secret := range []string{"hunter2", "s3cr3t", "private-plan", "--password", "--token"} {
			if strings.Contains(v, secret) {
				t.Errorf("fact %s leaks argv text %q: %q", k, secret, v)
			}
		}
	}
}

func TestHotProcLoginctlFailureLeavesClosingAbsent(t *testing.T) {
	root := hotFixture(t,
		hotSpec{
			pid: 101, comm: "loop", ageTicks: age48h, cpuTicks: pctOf48h(40), cmdline: "loop\x00",
			cgroup: "/user.slice/user-1000.slice/session-3.scope",
		},
		hotSpec{pid: 100, comm: "spin", ageTicks: age48h, cpuTicks: pctOf48h(20), cmdline: "spin\x00"},
	)
	src := &hotSrc{FixtureSource: FixtureSource{Dir: root}, states: map[string]string{}} // every loginctl fails
	f := hotRun(t, src, Options{})
	if f["hotproc.state"] != "observed" || f["hotproc.count"] != "2" {
		t.Fatalf("facts %v", f)
	}
	if v, ok := f["hotproc.closing_scope_count"]; ok {
		t.Fatalf("closing count must be absent when loginctl fails, got %q", v)
	}
	if _, ok := f["hotproc.reason"]; ok {
		t.Fatalf("a loginctl failure is not a scan error: %v", f)
	}
}

func TestHotProcNoSessionScopeNeedsNoLoginctl(t *testing.T) {
	root := hotFixture(t,
		hotSpec{pid: 100, comm: "spin", ageTicks: age48h, cpuTicks: pctOf48h(20), cmdline: "spin\x00"},
	)
	src := &hotSrc{FixtureSource: FixtureSource{Dir: root}}
	f := hotRun(t, src, Options{})
	if f["hotproc.closing_scope_count"] != "0" || len(src.calls) != 0 {
		t.Fatalf("closing=%q calls=%v", f["hotproc.closing_scope_count"], src.calls)
	}
}

func TestHotProcNoHotProcesses(t *testing.T) {
	root := hotFixture(t, hotSpec{pid: 100, comm: "idle", ageTicks: age48h, cpuTicks: 10, cmdline: "idle\x00"})
	f := hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: root}}, Options{})
	wantFacts(t, f, map[string]string{"hotproc.state": "observed", "hotproc.count": "0", "hotproc.closing_scope_count": "0", "hotproc.young_count": "0"})
}

func TestHotProcExcludesSelfAndAncestors(t *testing.T) {
	root := hotFixture(t,
		hotSpec{pid: 9000, ppid: 8000, comm: "fleet-host-age", ageTicks: age48h, cpuTicks: pctOf48h(50), cmdline: "agent\x00"},
		hotSpec{pid: 8000, ppid: 7000, comm: "systemd", ageTicks: age48h, cpuTicks: pctOf48h(50), cmdline: "systemd\x00"},
		hotSpec{pid: 7000, ppid: 1, comm: "tmux", ageTicks: age48h, cpuTicks: pctOf48h(50), cmdline: "tmux\x00"},
		hotSpec{pid: 6000, ppid: 1, comm: "sibling", ageTicks: age48h, cpuTicks: pctOf48h(50), cmdline: "sibling\x00"},
	)
	f := hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: root}}, Options{})
	if f["hotproc.count"] != "1" || !strings.HasPrefix(f["hotproc.top"], "pid=6000 ") {
		t.Fatalf("self and ancestors must be excluded: %v", f)
	}
}

func TestHotProcTopCapAndThresholds(t *testing.T) {
	var specs []hotSpec
	for i := 0; i < 7; i++ {
		specs = append(specs, hotSpec{pid: 200 + i, comm: "spin", ageTicks: age48h, cpuTicks: pctOf48h(int64(20 + i)), cmdline: "spin\x00"})
	}
	root := hotFixture(t, specs...)
	src := &hotSrc{FixtureSource: FixtureSource{Dir: root}}
	f := hotRun(t, src, Options{})
	top := strings.Split(f["hotproc.top"], ";")
	if f["hotproc.count"] != "7" || len(top) != 5 || !strings.HasPrefix(top[0], "pid=206 ") || !strings.HasPrefix(top[4], "pid=202 ") {
		t.Fatalf("count=%s top=%v", f["hotproc.count"], top)
	}
	// The thresholds are parameters: 24 percent and a 72 h age change the answer.
	f = hotRun(t, src, Options{HotProcCPUPct: 24})
	if f["hotproc.count"] != "2" {
		t.Fatalf("cpu threshold ignored: %v", f)
	}
	f = hotRun(t, src, Options{HotProcAge: 72 * time.Hour})
	if f["hotproc.count"] != "0" {
		t.Fatalf("age threshold ignored: %v", f)
	}
}

func TestHotProcOtherUIDNotCounted(t *testing.T) {
	root := hotFixture(t, hotSpec{pid: 100, comm: "spin", ageTicks: age48h, cpuTicks: pctOf48h(20), cmdline: "spin\x00"})
	other := os.Getuid() + 1
	f := hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: root}}, Options{UID: &other})
	if f["hotproc.state"] != "observed" || f["hotproc.count"] != "0" {
		t.Fatalf("a process of another uid was counted: %v", f)
	}
}

func TestHotProcSanitizesNames(t *testing.T) {
	root := hotFixture(t, hotSpec{
		pid: 100, comm: "a b)(c;d", ageTicks: age48h, cpuTicks: pctOf48h(20),
		cmdline: "sshd: user [priv]\x00", cgroup: "/x.slice/app-a\\x2db.scope",
	})
	f := hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: root}}, Options{})
	top := f["hotproc.top"]
	if !strings.Contains(top, "comm=a_b__c_d ") || !strings.Contains(top, "argv0=sshd: ") && !strings.Contains(top, "argv0=sshd_ ") {
		t.Fatalf("top %q", top)
	}
	if strings.Contains(top, "user") || strings.Contains(top, "priv") {
		t.Fatalf("a rewritten title leaked past its first word: %q", top)
	}
	for _, e := range strings.Split(top, ";") {
		if n := len(strings.Fields(e)); n != 8 {
			t.Fatalf("entry %q has %d space-separated fields, want 8", e, n)
		}
	}
}

func TestHotProcArgv0Cap(t *testing.T) {
	long := strings.Repeat("a", 90)
	root := hotFixture(t, hotSpec{pid: 100, comm: "spin", ageTicks: age48h, cpuTicks: pctOf48h(20), cmdline: "/opt/fleet-example/" + long + "\x00"})
	f := hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: root}}, Options{})
	if !strings.Contains(f["hotproc.top"], " argv0="+strings.Repeat("a", 40)+" ") {
		t.Fatalf("argv0 not capped at 40: %q", f["hotproc.top"])
	}
}

func TestHotProcScanBounds(t *testing.T) {
	root := hotFixture(t, hotSpec{pid: 100, comm: "spin", ageTicks: age48h, cpuTicks: pctOf48h(20), cmdline: "spin\x00"})
	src := &hotSrc{FixtureSource: FixtureSource{Dir: root}}
	tests := []struct {
		name   string
		o      Options
		reason string
	}{
		{"deadline", Options{HotProcDeadline: time.Nanosecond}, "deadline"},
		{"pid limit", Options{HotProcMaxPids: 1}, "pid_limit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.o
			if tc.reason == "pid_limit" { // two pids against a limit of one
				mustWrite(t, filepath.Join(root, "proc/101/stat"), "101 (x) S 1\n")
			}
			f := hotRun(t, src, o)
			wantFacts(t, f, map[string]string{"hotproc.state": "error", "hotproc.reason": tc.reason})
		})
	}
	// A cancelled parent context is a deadline too.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := map[string]string{}
	pid := 9000
	collectHotProc(ctx, src, Options{HotProcSelfPID: &pid}, hotNow, f)
	if f["hotproc.state"] != "error" || f["hotproc.reason"] != "deadline" {
		t.Fatalf("cancelled ctx: %v", f)
	}
}

func TestHotProcUnreadableProc(t *testing.T) {
	empty := t.TempDir()
	f := hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: empty}}, Options{})
	wantFacts(t, f, map[string]string{"hotproc.state": "error", "hotproc.reason": "no_uptime"})

	mustWrite(t, filepath.Join(empty, "proc/uptime"), "garbage\n")
	f = hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: empty}}, Options{})
	wantFacts(t, f, map[string]string{"hotproc.state": "error", "hotproc.reason": "no_uptime"})

	mustWrite(t, filepath.Join(empty, "proc/uptime"), "200000.00 1.00\n")
	f = hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: empty}}, Options{})
	wantFacts(t, f, map[string]string{"hotproc.state": "error", "hotproc.reason": "no_proc"})

	// A Source that cannot stat cannot attribute a process to a uid.
	mustWrite(t, filepath.Join(empty, "proc/100/stat"), "100 (x) S 1\n")
	f = hotRun(t, noStatSrc{FixtureSource{Dir: empty}}, Options{})
	wantFacts(t, f, map[string]string{"hotproc.state": "error", "hotproc.reason": "uid_unreadable"})
}

// noStatSrc hides the Statter side of a FixtureSource.
type noStatSrc struct{ f FixtureSource }

func (n noStatSrc) ReadFile(p string) ([]byte, error) { return n.f.ReadFile(p) }
func (n noStatSrc) Glob(p string) ([]string, error)   { return n.f.Glob(p) }
func (n noStatSrc) Run(ctx context.Context, name string, a ...string) ([]byte, error) {
	return n.f.Run(ctx, name, a...)
}

// Collect publishes the facts without touching labels, seats or Errors.
func TestHotProcCollectIsFactsOnly(t *testing.T) {
	root := hotFixture(t, hotSpec{pid: 100, comm: "spin", ageTicks: age48h, cpuTicks: pctOf48h(20), cmdline: "spin\x00"})
	pid := 9000
	opts := Options{Now: func() time.Time { return hotNow }, Hostname: "fx", HotProcSelfPID: &pid}
	with := Collect(context.Background(), &hotSrc{FixtureSource: FixtureSource{Dir: root}}, opts)
	if with.Facts["hotproc.state"] != "observed" || with.Facts["hotproc.count"] != "1" {
		t.Fatalf("facts %v", with.Facts)
	}
	for _, e := range with.Errors {
		if strings.Contains(e, "hotproc") {
			t.Fatalf("hotproc leaked into Errors: %v", with.Errors)
		}
	}
	bare := Collect(context.Background(), &hotSrc{FixtureSource: FixtureSource{Dir: t.TempDir()}}, opts)
	if bare.Facts["hotproc.state"] != "error" {
		t.Fatalf("facts %v", bare.Facts)
	}
	shape := func(r Report) string {
		var b strings.Builder
		for _, l := range r.Labels {
			fmt.Fprintf(&b, "%s=%q/%s;", l.Axis, l.Value, l.State)
		}
		fmt.Fprintf(&b, "seats=%d/%s errors=%d", r.Seats.Count, r.Seats.State, len(r.Errors))
		return b.String()
	}
	if shape(with) != shape(bare) {
		t.Fatalf("hotproc changed labels, seats or errors:\n%s\n%s", shape(with), shape(bare))
	}
}

// TestHotProcYoungWindow: the short window reports codex-named processes
// between 10 min and 24 h old above 50% CPU, by comm or argv0, hottest first;
// it skips the too young, the cool, other names and the old (those stay in
// hotproc.count); "*" matches any name; a negative or too long age turns it off.
func TestHotProcYoungWindow(t *testing.T) {
	const age5m, age2h = hotHour / 12, 2 * hotHour
	root := hotFixture(t,
		hotSpec{pid: 200, comm: "codex", ageTicks: age1h, cpuTicks: age1h * 90 / 100, cmdline: "codex\x00exec\x00--secret-prompt\x00"},
		hotSpec{pid: 201, comm: "tokio-runtime-w", ageTicks: age2h, cpuTicks: age2h * 70 / 100, cmdline: "/home/x/.local/bin/Codex-acct\x00resume\x00"},
		hotSpec{pid: 202, comm: "codex", ageTicks: age1h, cpuTicks: age1h * 30 / 100, cmdline: "codex\x00"},   // cool
		hotSpec{pid: 203, comm: "codex", ageTicks: age5m, cpuTicks: age5m * 99 / 100, cmdline: "codex\x00"},   // too young
		hotSpec{pid: 204, comm: "go", ageTicks: age1h, cpuTicks: age1h * 95 / 100, cmdline: "go\x00test\x00"}, // other name
		hotSpec{pid: 205, comm: "codex", ageTicks: age48h, cpuTicks: pctOf48h(20), cmdline: "codex\x00"},      // old: hotproc.count
	)
	src := &hotSrc{FixtureSource: FixtureSource{Dir: root}}
	f := hotRun(t, src, Options{})
	start := func(ticks int64) string {
		return hotNow.Add(-time.Duration(ticks) * time.Second / hotClkTck).Format(time.RFC3339)
	}
	cg := "/user.slice/user-1000.slice/user@1000.service/app.slice/x.service"
	wantFacts(t, f, map[string]string{
		"hotproc.state": "observed", "hotproc.count": "1", "hotproc.closing_scope_count": "0",
		"hotproc.top":         "pid=205 start=" + start(age48h) + " cpu_pct=20 comm=codex argv0=codex etimes=172800 cgroup=" + cg + " sigcgt=0000000000000000",
		"hotproc.young_count": "2",
		"hotproc.young_top": "pid=200 start=" + start(age1h) + " cpu_pct=90 comm=codex argv0=codex etimes=3600 cgroup=" + cg + " sigcgt=0000000000000000;" +
			"pid=201 start=" + start(age2h) + " cpu_pct=70 comm=tokio-runtime-w argv0=Codex-acct etimes=7200 cgroup=" + cg + " sigcgt=0000000000000000",
	})
	if strings.Contains(f["hotproc.young_top"], "secret-prompt") {
		t.Fatalf("young_top leaks argv: %q", f["hotproc.young_top"])
	}

	f = hotRun(t, src, Options{HotProcYoungMatch: " * "})
	if f["hotproc.young_count"] != "3" || !strings.HasPrefix(f["hotproc.young_top"], "pid=204 ") {
		t.Fatalf("match *: %v", f)
	}
	f = hotRun(t, src, Options{HotProcYoungMatch: "go,zzz", HotProcYoungCPUPct: 20})
	if f["hotproc.young_count"] != "1" || !strings.HasPrefix(f["hotproc.young_top"], "pid=204 ") {
		t.Fatalf("match go: %v", f)
	}
	f = hotRun(t, src, Options{HotProcYoungAge: time.Minute})
	if f["hotproc.young_count"] != "3" {
		t.Fatalf("1 min window takes the 5 min old one too: %v", f)
	}
	for _, o := range []Options{{HotProcYoungAge: -1}, {HotProcYoungAge: 24 * time.Hour}, {HotProcAge: 5 * time.Minute}} {
		f = hotRun(t, src, o)
		for _, k := range []string{"hotproc.young_count", "hotproc.young_top"} {
			if _, ok := f[k]; ok {
				t.Errorf("window off (%+v): %s present: %v", o, k, f)
			}
		}
	}
}

// TestHotProcYoungExcludesSelfAndAncestors: the agent's own codex-named
// ancestors are not reported by the short window either.
func TestHotProcYoungExcludesSelfAndAncestors(t *testing.T) {
	root := hotFixture(t,
		hotSpec{pid: 9000, ppid: 8000, comm: "fleet-host-age", ageTicks: hotHour, cpuTicks: hotHour, cmdline: "agent\x00"},
		hotSpec{pid: 8000, ppid: 1, comm: "codex", ageTicks: hotHour, cpuTicks: hotHour * 9 / 10, cmdline: "codex\x00"},
		hotSpec{pid: 7000, ppid: 1, comm: "codex", ageTicks: hotHour, cpuTicks: hotHour * 8 / 10, cmdline: "codex\x00"},
	)
	f := hotRun(t, &hotSrc{FixtureSource: FixtureSource{Dir: root}}, Options{})
	if f["hotproc.young_count"] != "1" || !strings.HasPrefix(f["hotproc.young_top"], "pid=7000 ") {
		t.Fatalf("young window must exclude ancestors: %v", f)
	}
}
