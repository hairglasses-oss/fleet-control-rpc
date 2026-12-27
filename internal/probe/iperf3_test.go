package probe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// countingSource wraps a FixtureSource and counts iperf3 invocations and the
// argv of the last one.
type countingSource struct {
	FixtureSource
	iperf3Runs int
	lastArgs   []string
	noExec     bool
}

func (c *countingSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "iperf3" {
		c.iperf3Runs++
		c.lastArgs = append([]string{}, args...)
		if c.noExec {
			return nil, ErrNoExec
		}
	}
	return c.FixtureSource.Run(ctx, name, args...)
}

const iperf3OK = `{"start":{},"intervals":[],"end":{"sum_sent":{"bits_per_second":950000000},"sum_received":{"bits_per_second":941370000}}}`

// copyTree copies a fixture tree so a test can overlay files on it.
func copyTree(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.Walk(from, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		if fi.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// iperf3Fixture builds a complete host tree (testdata/host-node-1-like, every
// axis observed) overlaid with a direct fleet peer (so net=lan with a 1 ms
// ping) and the given iperf3 fixture ("" = none, "ERR" = non-zero exit).
func iperf3Fixture(t *testing.T, iperf string) string {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, filepath.Join("testdata", "host-node-1-like"), dir)
	mustWrite(t, filepath.Join(dir, "cmd", "tailscale.status.out"),
		tsStatusJSON("Running", tsPeerJSON("workstation-alpha", "198.51.100.13", "sfo", "[fd00::3]:41641", "", true)))
	mustWrite(t, filepath.Join(dir, "cmd", "tailscale.ping.out"), "pong from workstation-alpha (198.51.100.13) via [fd00::3]:41641 in 1ms\n")
	switch iperf {
	case "":
	case "ERR":
		mustWrite(t, filepath.Join(dir, "cmd", "iperf3.err"), "")
	default:
		mustWrite(t, filepath.Join(dir, "cmd", "iperf3.out"), iperf)
	}
	return dir
}

func iperfOpts(t *testing.T, now *time.Time, interval time.Duration) Options {
	return Options{
		PingPeer:       "workstation-alpha",
		Hostname:       "h",
		Now:            func() time.Time { return *now },
		Iperf3Interval: interval,
		Iperf3State:    filepath.Join(t.TempDir(), "state", "iperf3.json"),
	}
}

func netLabel(t *testing.T, r Report) Label {
	t.Helper()
	for _, l := range r.Labels {
		if l.Axis == AxisNet {
			return l
		}
	}
	t.Fatal("no net label")
	return Label{}
}

func TestIperf3Observed(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, iperf3OK)}}
	o := iperfOpts(t, &now, time.Hour)
	r := Collect(context.Background(), src, o)
	f := r.Facts
	if f["net.iperf3_state"] != "observed" || f["net.iperf3_mbps"] != "941.37" || f["net.iperf3_peer"] != "workstation-alpha" ||
		f["net.iperf3_at"] != "2026-11-08T12:00:00Z" || f["net.iperf3_age_s"] != "0" || f["net.iperf3_reason"] != "" {
		t.Fatalf("facts %v", f)
	}
	if src.iperf3Runs != 1 {
		t.Fatalf("runs %d", src.iperf3Runs)
	}
	want := []string{"-c", "workstation-alpha", "-t", "5", "-J", "--connect-timeout", "3000"}
	if !reflect.DeepEqual(src.lastArgs, want) {
		t.Fatalf("argv %v", src.lastArgs)
	}
	if ev := netLabel(t, r).Evidence; ev["iperf3_mbps"] != "941.37" || ev["iperf3_state"] != "observed" {
		t.Fatalf("evidence %v", ev)
	}
	if len(r.Errors) != 0 {
		t.Fatalf("errors %v", r.Errors)
	}
	fi, err := os.Stat(o.Iperf3State)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file %v %v", fi, err)
	}
	di, _ := os.Stat(filepath.Dir(o.Iperf3State))
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode %v", di.Mode())
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(o.Iperf3State), ".iperf3-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestIperf3FallsBackToSumSent(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, `{"end":{"sum_sent":{"bits_per_second":2500000000}}}`)}}
	r := Collect(context.Background(), src, iperfOpts(t, &now, time.Hour))
	if r.Facts["net.iperf3_state"] != "observed" || r.Facts["net.iperf3_mbps"] != "2500.00" {
		t.Fatalf("facts %v", r.Facts)
	}
}

// TestIperf3CachedWithinInterval: a second tick inside the interval does not
// run iperf3 and re-publishes the first result with its ORIGINAL timestamp.
func TestIperf3CachedWithinInterval(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	now := t0
	src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, iperf3OK)}}
	o := iperfOpts(t, &now, time.Hour)
	Collect(context.Background(), src, o)
	now = t0.Add(59*time.Minute + 30*time.Second)
	r := Collect(context.Background(), src, o)
	if src.iperf3Runs != 1 {
		t.Fatalf("iperf3 ran %d times inside the interval", src.iperf3Runs)
	}
	f := r.Facts
	if f["net.iperf3_state"] != "observed" || f["net.iperf3_mbps"] != "941.37" ||
		f["net.iperf3_at"] != "2026-11-08T12:00:00Z" || f["net.iperf3_age_s"] != "3570" {
		t.Fatalf("cached facts %v", f)
	}
}

func TestIperf3RerunsAfterInterval(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	now := t0
	dir := iperf3Fixture(t, iperf3OK)
	src := &countingSource{FixtureSource: FixtureSource{Dir: dir}}
	o := iperfOpts(t, &now, time.Hour)
	Collect(context.Background(), src, o)
	mustWrite(t, filepath.Join(dir, "cmd", "iperf3.out"), `{"end":{"sum_received":{"bits_per_second":100000000}}}`)
	now = t0.Add(time.Hour) // exactly the interval: due
	r := Collect(context.Background(), src, o)
	if src.iperf3Runs != 2 {
		t.Fatalf("runs %d", src.iperf3Runs)
	}
	if r.Facts["net.iperf3_mbps"] != "100.00" || r.Facts["net.iperf3_at"] != "2026-11-08T13:00:00Z" || r.Facts["net.iperf3_age_s"] != "0" {
		t.Fatalf("facts %v", r.Facts)
	}
}

// TestIperf3CacheIgnoredForOtherPeerOrFuture: a cache written for another peer
// or dated in the future is not trusted.
func TestIperf3CacheIgnoredForOtherPeerOrFuture(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	now := t0
	src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, iperf3OK)}}
	o := iperfOpts(t, &now, time.Hour)
	Collect(context.Background(), src, o)
	o2 := o
	o2.PingPeer = "studio-host"
	Collect(context.Background(), src, o2)
	if src.iperf3Runs != 2 {
		t.Fatalf("other peer reused cache: runs %d", src.iperf3Runs)
	}
	now = t0.Add(-10 * time.Minute) // clock went back: entry is from the future
	Collect(context.Background(), src, o2)
	if src.iperf3Runs != 3 {
		t.Fatalf("future-dated entry reused: runs %d", src.iperf3Runs)
	}
}

// TestIperf3FailureIsCachedToo: a dead target is retried once per interval, not
// on every 60 s tick.
func TestIperf3FailureIsCachedToo(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	now := t0
	src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, "ERR")}}
	o := iperfOpts(t, &now, time.Hour)
	Collect(context.Background(), src, o)
	now = t0.Add(time.Minute)
	r := Collect(context.Background(), src, o)
	if src.iperf3Runs != 1 || r.Facts["net.iperf3_state"] != "unknown" || r.Facts["net.iperf3_reason"] != "run_failed" ||
		r.Facts["net.iperf3_at"] != "2026-11-08T12:00:00Z" {
		t.Fatalf("runs %d facts %v", src.iperf3Runs, r.Facts)
	}
}

func TestIperf3Unknown(t *testing.T) {
	tests := []struct {
		name, fixture, reason, detailIn string
	}{
		{"error field", `{"start":{},"end":{"sum_received":{"bits_per_second":9e8}},"error":"unable to connect to server: Connection refused"}`, "iperf3_error", "Connection refused"},
		{"non-zero exit", "ERR", "run_failed", "fixture"},
		{"not json", "iperf3: error - nope", "bad_json", ""},
		{"no sums", `{"end":{}}`, "no_bandwidth", ""},
		{"zero bandwidth", `{"end":{"sum_received":{"bits_per_second":0},"sum_sent":{"bits_per_second":0}}}`, "no_bandwidth", ""},
		{"no fixture", "", "run_failed", "no command fixture"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
			src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, tc.fixture)}}
			r := Collect(context.Background(), src, iperfOpts(t, &now, time.Hour))
			f := r.Facts
			if f["net.iperf3_state"] != "unknown" || f["net.iperf3_reason"] != tc.reason {
				t.Fatalf("facts %v", f)
			}
			if _, ok := f["net.iperf3_mbps"]; ok {
				t.Fatalf("unknown run published mbps: %v", f)
			}
			if !strings.Contains(f["net.iperf3_detail"], tc.detailIn) {
				t.Fatalf("detail %q lacks %q", f["net.iperf3_detail"], tc.detailIn)
			}
			if l := netLabel(t, r); l.State != StateObserved || l.Value != "lan" {
				t.Fatalf("iperf3 failure moved the net label: %+v", l)
			}
			if len(r.Errors) != 0 {
				t.Fatalf("iperf3 failure leaked into Errors: %v", r.Errors)
			}
		})
	}
}

func TestIperf3NonZeroExitKeepsJSONErrorDetail(t *testing.T) {
	var s errSource
	s.out = []byte(`{"error":"unable to connect to server: Connection refused"}`)
	s.err = errors.New("exit status 1")
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	facts := map[string]string{}
	collectIperf3(context.Background(), s, iperfOpts(t, &now, time.Hour), now, facts, "")
	if facts["net.iperf3_reason"] != "run_failed" || !strings.Contains(facts["net.iperf3_detail"], "Connection refused") {
		t.Fatalf("facts %v", facts)
	}
}

// errSource returns canned output and error for every command.
type errSource struct {
	FixtureSource
	out []byte
	err error
}

func (e errSource) Run(context.Context, string, ...string) ([]byte, error) { return e.out, e.err }

func TestIperf3Timeout(t *testing.T) {
	old := iperf3Timeout
	iperf3Timeout = 20 * time.Millisecond
	defer func() { iperf3Timeout = old }()
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	facts := map[string]string{}
	collectIperf3(context.Background(), blockingSource{}, iperfOpts(t, &now, time.Hour), now, facts, "")
	if facts["net.iperf3_state"] != "unknown" || facts["net.iperf3_reason"] != "timeout" {
		t.Fatalf("facts %v", facts)
	}
}

type blockingSource struct{ FixtureSource }

func (blockingSource) Run(ctx context.Context, _ string, _ ...string) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestIperf3Skipped(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		mut    func(*Options)
		reason string
		noExec bool
	}{
		{"interval 0", func(o *Options) { o.Iperf3Interval = 0 }, "disabled", false},
		{"negative interval", func(o *Options) { o.Iperf3Interval = -time.Second }, "disabled", false},
		{"no peer", func(o *Options) { o.PingPeer = "" }, "no_peer", false},
		{"option-looking peer", func(o *Options) { o.PingPeer = "-s" }, "bad_peer", false},
		{"peer with space", func(o *Options) { o.PingPeer = "a b" }, "bad_peer", false},
		{"no state path", func(o *Options) { o.Iperf3State = "" }, "no_state_path", false},
		{"exec disabled", func(o *Options) {}, "exec_disabled", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, iperf3OK)}, noExec: tc.noExec}
			o := iperfOpts(t, &now, time.Hour)
			tc.mut(&o)
			r := Collect(context.Background(), src, o)
			if r.Facts["net.iperf3_state"] != "skipped" || r.Facts["net.iperf3_reason"] != tc.reason {
				t.Fatalf("facts %v", r.Facts)
			}
			if tc.reason != "exec_disabled" && src.iperf3Runs != 0 {
				t.Fatalf("iperf3 ran while skipped (%d)", src.iperf3Runs)
			}
			if _, ok := r.Facts["net.iperf3_mbps"]; ok {
				t.Fatalf("skipped published mbps: %v", r.Facts)
			}
			// A bad peer also matches no tailscale peer, so net itself reads
			// unknown by its pre-existing rule; that is not iperf3's doing.
			if tc.reason != "bad_peer" && len(r.Errors) != 0 {
				t.Fatalf("errors %v", r.Errors)
			}
			if tc.reason == "exec_disabled" {
				if _, err := os.Stat(o.Iperf3State); err == nil {
					t.Fatal("exec_disabled wrote a state file")
				}
			}
		})
	}
}

// TestIperf3NeverChangesLabels: every label (value, state, reason) is identical
// with iperf3 disabled, observed, failing and cached.
func TestIperf3NeverChangesLabels(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	base := Collect(context.Background(), &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, iperf3OK)}}, func() Options {
		o := iperfOpts(t, &now, 0)
		return o
	}())
	strip := func(r Report) []Label {
		out := make([]Label, len(r.Labels))
		for i, l := range r.Labels {
			l.Evidence = nil // iperf3 adds evidence keys by design; values/state/reason must not move
			out[i] = l
		}
		return out
	}
	for _, fx := range []string{iperf3OK, "ERR", `{"error":"x"}`, ""} {
		src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, fx)}}
		o := iperfOpts(t, &now, time.Hour)
		for i := 0; i < 2; i++ { // second pass is the cached path
			r := Collect(context.Background(), src, o)
			if !reflect.DeepEqual(strip(r), strip(base)) {
				t.Fatalf("labels differ with iperf3 fixture %q\n got %+v\nwant %+v", fx, strip(r), strip(base))
			}
			if !reflect.DeepEqual(r.Errors, base.Errors) || r.Seats != base.Seats {
				t.Fatalf("errors/seats differ: %v vs %v", r.Errors, base.Errors)
			}
		}
	}
	if v := netLabel(t, base); v.Value != "lan" {
		t.Fatalf("baseline net %+v", v)
	}
}

// TestIperf3UnknownNetLabelStillPublishesFacts: when the net label is unknown
// (tailscale down) the iperf3 facts are still facts and the label is untouched.
func TestIperf3UnknownNetLabelHasNoEvidenceMap(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	src := &countingSource{FixtureSource: FixtureSource{Dir: t.TempDir()}}
	r := Collect(context.Background(), src, iperfOpts(t, &now, time.Hour))
	if l := netLabel(t, r); l.State != StateUnknown || l.Evidence != nil {
		t.Fatalf("net %+v", l)
	}
}

// TestIperf3StateWriteFailureStillRateLimits: with an unwritable state path the
// result is published and the next tick still does not re-run iperf3.
func TestIperf3StateWriteFailureStillRateLimits(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	now := t0
	blocker := filepath.Join(t.TempDir(), "file")
	mustWrite(t, blocker, "x")
	src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, iperf3OK)}}
	o := iperfOpts(t, &now, time.Hour)
	o.Iperf3State = filepath.Join(blocker, "sub", "iperf3.json") // parent is a regular file
	r := Collect(context.Background(), src, o)
	if r.Facts["net.iperf3_state"] != "observed" {
		t.Fatalf("facts %v", r.Facts)
	}
	now = t0.Add(time.Minute)
	Collect(context.Background(), src, o)
	if src.iperf3Runs != 1 {
		t.Fatalf("iperf3 ran %d times with an unwritable state file", src.iperf3Runs)
	}
}

func TestIperf3CorruptStateRerunsAndRepairs(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, iperf3OK)}}
	o := iperfOpts(t, &now, time.Hour)
	mustWrite(t, o.Iperf3State, "{not json")
	Collect(context.Background(), src, o)
	Collect(context.Background(), src, o)
	if src.iperf3Runs != 1 {
		t.Fatalf("runs %d", src.iperf3Runs)
	}
}

func TestDefaultIperf3StatePath(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := DefaultIperf3StatePath(env(map[string]string{"XDG_STATE_HOME": "/x", "HOME": "/h"})); got != "/x/fleet-host-probe/iperf3.json" {
		t.Fatal(got)
	}
	if got := DefaultIperf3StatePath(env(map[string]string{"HOME": "/h"})); got != "/h/.local/state/fleet-host-probe/iperf3.json" {
		t.Fatal(got)
	}
	if got := DefaultIperf3StatePath(env(nil)); got != "" {
		t.Fatal(got)
	}
}

// TestIperf3SkipsOnRelayPath: a relayed path carries control traffic and SSH
// only (the fleet standard), so no 5 s bulk test runs and the label stays relay.
func TestIperf3SkipsOnRelayPath(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	dir := iperf3Fixture(t, iperf3OK)
	mustWrite(t, filepath.Join(dir, "cmd", "tailscale.status.out"),
		tsStatusJSON("Running", tsPeerJSON("workstation-alpha", "198.51.100.13", "sfo", "", "", true)))
	src := &countingSource{FixtureSource: FixtureSource{Dir: dir}}
	r := Collect(context.Background(), src, iperfOpts(t, &now, time.Hour))
	if l := netLabel(t, r); l.State != StateObserved || l.Value != "relay" {
		t.Fatalf("net label %+v, want observed relay", l)
	}
	if src.iperf3Runs != 0 || r.Facts["net.iperf3_state"] != "skipped" || r.Facts["net.iperf3_reason"] != "relay_path" {
		t.Fatalf("runs=%d facts %v", src.iperf3Runs, r.Facts)
	}
}

// TestIperf3ExpiredFilePlusFailingWrite: an old valid state file and a write
// that now fails must not make every tick re-run the test (the newer in-memory
// entry wins over the stale file).
func TestIperf3ExpiredFilePlusFailingWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory write permission")
	}
	t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	now := t0
	src := &countingSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, iperf3OK)}}
	o := iperfOpts(t, &now, time.Hour)
	if err := writeIperf3Entry(o.Iperf3State, iperf3Entry{Peer: "workstation-alpha", At: t0.Add(-2 * time.Hour), State: StateObserved, Mbps: 1}); err != nil {
		t.Fatal(err)
	}
	d := filepath.Dir(o.Iperf3State)
	if err := os.Chmod(d, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(d, 0o700) })
	Collect(context.Background(), src, o)
	now = t0.Add(time.Minute)
	r := Collect(context.Background(), src, o)
	if src.iperf3Runs != 1 || r.Facts["net.iperf3_state"] != "observed" {
		t.Fatalf("iperf3 ran %d times (want 1); facts %v", src.iperf3Runs, r.Facts)
	}
}

// TestIperf3KilledChildIsTimeout: RealSource's own timeout kills the child,
// which surfaces as "signal: killed"; that is a timeout, not run_failed.
func TestIperf3KilledChildIsTimeout(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	facts := map[string]string{}
	collectIperf3(context.Background(), errSource{err: errors.New("signal: killed")}, iperfOpts(t, &now, time.Hour), now, facts, "")
	if facts["net.iperf3_reason"] != "timeout" {
		t.Fatalf("facts %v", facts)
	}
}

// seqSource answers each iperf3 run with the next canned (out, err) pair.
type seqSource struct {
	FixtureSource
	outs []string
	errs []error
	runs int
}

func (s *seqSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "iperf3" {
		return s.FixtureSource.Run(ctx, name, args...)
	}
	i := min(s.runs, len(s.outs)-1)
	s.runs++
	return []byte(s.outs[i]), s.errs[i]
}

// TestIperf3BusyServerRetriesSoon: a busy peer server is server_busy and is
// retried after iperf3BusyRetry, not after the full interval; any other
// failure keeps the full interval (the red control).
func TestIperf3BusyServerRetriesSoon(t *testing.T) {
	busy := `{"start":{},"end":{},"error":"the server is busy running a test. try again later"}`
	for _, tc := range []struct {
		name, first string
		err         error
		reason      string
		rerun       bool
	}{
		{"busy, non-zero exit", busy, errors.New("exit status 1"), "server_busy", true},
		{"busy, error field", busy, nil, "server_busy", true},
		{"refused (control)", `{"error":"unable to connect to server: Connection refused"}`, errors.New("exit status 1"), "run_failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
			now := t0
			src := &seqSource{FixtureSource: FixtureSource{Dir: iperf3Fixture(t, "")}, outs: []string{tc.first, iperf3OK}, errs: []error{tc.err, nil}}
			o := iperfOpts(t, &now, time.Hour)
			r := Collect(context.Background(), src, o)
			if r.Facts["net.iperf3_reason"] != tc.reason {
				t.Fatalf("facts %v", r.Facts)
			}
			now = t0.Add(iperf3BusyRetry - time.Second)
			Collect(context.Background(), src, o)
			if src.runs != 1 {
				t.Fatalf("reran inside the busy retry: %d runs", src.runs)
			}
			now = t0.Add(iperf3BusyRetry)
			r = Collect(context.Background(), src, o)
			if got := src.runs == 2; got != tc.rerun {
				t.Fatalf("runs %d, want rerun=%v; facts %v", src.runs, tc.rerun, r.Facts)
			}
			if tc.rerun && r.Facts["net.iperf3_state"] != "observed" {
				t.Fatalf("retry not observed: %v", r.Facts)
			}
		})
	}
}
