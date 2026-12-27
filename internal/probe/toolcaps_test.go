package probe

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// toolCountSource wraps a FixtureSource and counts Run calls.
type toolCountSource struct {
	FixtureSource
	runs *int64
}

func (c toolCountSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	atomic.AddInt64(c.runs, 1)
	return c.FixtureSource.Run(ctx, name, args...)
}

// toolNoStatSource has no Stat method, so presence is unobservable.
type toolNoStatSource struct{ f FixtureSource }

func (n toolNoStatSource) ReadFile(p string) ([]byte, error) { return n.f.ReadFile(p) }
func (n toolNoStatSource) Glob(p string) ([]string, error)   { return n.f.Glob(p) }
func (n toolNoStatSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return n.f.Run(ctx, name, args...)
}

func writeFile(t *testing.T, p string, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// toolFixture builds a tree with claude, codex and agy executables in /bin and
// a non-executable cline; cline is therefore absent.
func toolFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range []string{"claude", "codex", "agy"} {
		writeFile(t, filepath.Join(dir, "bin", n), "#!/bin/sh\n", 0o755)
	}
	writeFile(t, filepath.Join(dir, "bin", "cline"), "#!/bin/sh\n", 0o644)
	cmd := filepath.Join(dir, "cmd")
	writeFile(t, filepath.Join(cmd, "claude.__version.out"), "2.1.323 (Claude Code)\n", 0o644)
	writeFile(t, filepath.Join(cmd, "claude.__help.out"), "Usage: claude\n  -p, --print  non-interactive output\n", 0o644)
	writeFile(t, filepath.Join(cmd, "codex.__version.out"), "codex-cli 0.167.2\n", 0o644)
	writeFile(t, filepath.Join(cmd, "codex.__help.out"), "Commands:\n  exec              Run Codex non-interactively\n", 0o644)
	writeFile(t, filepath.Join(cmd, "agy.__version.out"), "no version here\n", 0o644)
	writeFile(t, filepath.Join(cmd, "agy.__help.err"), "", 0o644)
	return dir
}

func resetToolCapsMem() {
	toolCapsMu.Lock()
	toolCapsMem = map[string]map[string]toolCapEntry{}
	toolCapsMu.Unlock()
}

func toolOpts(cache string) Options {
	return Options{ToolDirs: []string{"/nope", "/bin"}, ToolCapsCache: cache}
}

func TestToolCapsFacts(t *testing.T) {
	resetToolCapsMem()
	dir := toolFixture(t)
	now := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	facts := map[string]string{}
	collectToolCaps(context.Background(), FixtureSource{Dir: dir}, toolOpts(""), now, facts)
	want := map[string]string{
		"tool.claude.present": "yes", "tool.claude.version": "2.1.323", "tool.claude.headless": "yes",
		"tool.claude.checked_at": "2026-11-13T16:00:00Z",
		"tool.codex.present":     "yes", "tool.codex.version": "0.167.2", "tool.codex.headless": "yes",
		"tool.codex.checked_at": "2026-11-13T16:00:00Z",
		// agy: --version did not parse (no version key) and --help failed.
		"tool.agy.present": "yes", "tool.agy.headless": "unknown", "tool.agy.checked_at": "2026-11-13T16:00:00Z",
		// cline: a non-executable file is not a tool.
		"tool.cline.present": "no",
	}
	if len(facts) != len(want) {
		t.Errorf("got %d facts, want %d: %v", len(facts), len(want), facts)
	}
	for k, v := range want {
		if facts[k] != v {
			t.Errorf("%s = %q, want %q", k, facts[k], v)
		}
	}
}

func TestToolCapsHeadlessNo(t *testing.T) {
	resetToolCapsMem()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "bin", "cline"), "", 0o755)
	writeFile(t, filepath.Join(dir, "cmd", "cline.__version.out"), "3.0.74\n", 0o644)
	writeFile(t, filepath.Join(dir, "cmd", "cline.__help.out"), "Usage: cline [options]\n  --json  output JSON\n", 0o644)
	facts := map[string]string{}
	collectToolCaps(context.Background(), FixtureSource{Dir: dir}, toolOpts(""), time.Now(), facts)
	if facts["tool.cline.headless"] != "no" || facts["tool.cline.version"] != "3.0.74" {
		t.Fatalf("cline facts = %v", facts)
	}
	// A help text carrying the marker flips it.
	resetToolCapsMem()
	writeFile(t, filepath.Join(dir, "cmd", "cline.__help.out"), "  -y, --yolo  auto-approve\n", 0o644)
	facts = map[string]string{}
	collectToolCaps(context.Background(), FixtureSource{Dir: dir}, toolOpts(""), time.Now(), facts)
	if facts["tool.cline.headless"] != "yes" {
		t.Fatalf("cline headless = %q, want yes", facts["tool.cline.headless"])
	}
}

func TestToolCapsCachedUntilBinaryChanges(t *testing.T) {
	resetToolCapsMem()
	dir := toolFixture(t)
	cache := filepath.Join(t.TempDir(), "toolcaps.json")
	var runs int64
	src := toolCountSource{FixtureSource{Dir: dir}, &runs}
	now := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	collectToolCaps(context.Background(), src, toolOpts(cache), now, map[string]string{})
	first := atomic.LoadInt64(&runs)
	if first != 6 { // --version and --help for claude, codex and agy
		t.Fatalf("first collect ran %d commands, want 6", first)
	}
	// The next tick inside the TTL runs nothing for claude and codex; agy's
	// failed help is retried only after ToolCapsFailTTL.
	writeFile(t, filepath.Join(dir, "cmd", "claude.__version.out"), "9.9.9\n", 0o644)
	facts := map[string]string{}
	collectToolCaps(context.Background(), src, toolOpts(cache), now.Add(time.Minute), facts)
	if n := atomic.LoadInt64(&runs) - first; n != 0 {
		t.Fatalf("second collect ran %d commands, want 0", n)
	}
	if facts["tool.claude.version"] != "2.1.323" || facts["tool.claude.checked_at"] != "2026-11-13T16:00:00Z" {
		t.Fatalf("cached claude facts = %v", facts)
	}
	// A new process (empty memory) reads the file cache.
	resetToolCapsMem()
	facts = map[string]string{}
	collectToolCaps(context.Background(), src, toolOpts(cache), now.Add(2*time.Minute), facts)
	if n := atomic.LoadInt64(&runs) - first; n != 0 || facts["tool.claude.version"] != "2.1.323" {
		t.Fatalf("file cache: %d runs, facts %v", n, facts)
	}
	if fi, err := os.Stat(cache); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode: %v %v", fi, err)
	}
	// Replacing the binary (new mtime) re-runs claude only.
	mt := now.Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "bin", "claude"), mt, mt); err != nil {
		t.Fatal(err)
	}
	before := atomic.LoadInt64(&runs)
	facts = map[string]string{}
	collectToolCaps(context.Background(), src, toolOpts(cache), now.Add(3*time.Minute), facts)
	if n := atomic.LoadInt64(&runs) - before; n != 2 {
		t.Fatalf("after replace ran %d commands, want 2", n)
	}
	if facts["tool.claude.version"] != "9.9.9" {
		t.Fatalf("claude version after replace = %q", facts["tool.claude.version"])
	}
	// Past ToolCapsFailTTL agy's failed help is retried; past ToolCapsTTL all are.
	before = atomic.LoadInt64(&runs)
	collectToolCaps(context.Background(), src, toolOpts(cache), now.Add(ToolCapsFailTTL+4*time.Minute), map[string]string{})
	if n := atomic.LoadInt64(&runs) - before; n != 2 {
		t.Fatalf("after fail TTL ran %d commands, want 2 (agy)", n)
	}
	before = atomic.LoadInt64(&runs)
	collectToolCaps(context.Background(), src, toolOpts(cache), now.Add(ToolCapsTTL+time.Hour), map[string]string{})
	if n := atomic.LoadInt64(&runs) - before; n != 6 {
		t.Fatalf("after TTL ran %d commands, want 6", n)
	}
}

func TestToolCapsNoStatIsUnknown(t *testing.T) {
	resetToolCapsMem()
	facts := map[string]string{}
	collectToolCaps(context.Background(), toolNoStatSource{FixtureSource{Dir: toolFixture(t)}}, toolOpts(""), time.Now(), facts)
	for _, n := range ToolNames {
		if facts["tool."+n+".present"] != "unknown" {
			t.Errorf("%s present = %q, want unknown", n, facts["tool."+n+".present"])
		}
	}
	if len(facts) != len(ToolNames) {
		t.Errorf("facts = %v, want presence only", facts)
	}
}

func TestToolCapsCancelledNotCached(t *testing.T) {
	resetToolCapsMem()
	dir := toolFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	facts := map[string]string{}
	collectToolCaps(ctx, FixtureSource{Dir: dir}, toolOpts(""), time.Now(), facts)
	if facts["tool.claude.present"] != "yes" || facts["tool.claude.headless"] != "unknown" {
		t.Fatalf("cancelled facts = %v", facts)
	}
	if _, ok := facts["tool.claude.checked_at"]; ok {
		t.Fatalf("a cancelled run must not publish checked_at: %v", facts)
	}
	toolCapsMu.Lock()
	n := len(toolCapsMem[""])
	toolCapsMu.Unlock()
	if n != 0 {
		t.Fatalf("cancelled run cached %d entries", n)
	}
}

func TestToolSearchDirsDefault(t *testing.T) {
	env := map[string]string{"HOME": "/home/user", "PATH": "/usr/bin:relative:/opt/fleet-example:/usr/local/bin"}
	got := toolSearchDirs(Options{Getenv: func(k string) string { return env[k] }})
	want := []string{"/home/user/.local/bin", "/usr/bin", "/opt/fleet-example", "/usr/local/bin"}
	if len(got) != len(want) {
		t.Fatalf("dirs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dirs = %v, want %v", got, want)
		}
	}
}

func TestParseToolVersion(t *testing.T) {
	for in, want := range map[string]string{
		"2.1.323 (Claude Code)\n":       "2.1.323",
		"codex-cli 0.167.2\n":           "0.167.2",
		"\n1.5.8\n":                     "1.5.8",
		"v3.0.74-beta.1":                "3.0.74-beta.1",
		"no digits":                     "",
		"{\"elapsed_s\":0.25}\n1.5.8\n": "1.5.8",
		"time=08:08:54.209952465-08:00 starting\n2.0.1\n":                                "2.0.1",
		"{\"time\":\"2026-11-13T08:08:54.209952465-08:00\",\"level\":\"INFO\"}\n1.5.8\n": "1.5.8",
	} {
		got, ok := parseToolVersion([]byte(in))
		if got != want || ok != (want != "") {
			t.Errorf("parseToolVersion(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
}

// stderrHelpSource answers --help only through RunCombined, like agy, which
// prints its help to stderr: Run (stdout only) sees nothing.
type stderrHelpSource struct{ FixtureSource }

func (s stderrHelpSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if len(args) > 0 && args[0] == "--help" {
		return []byte{}, nil
	}
	return s.FixtureSource.Run(ctx, name, args...)
}

func (s stderrHelpSource) RunCombined(ctx context.Context, name string, args ...string) ([]byte, error) {
	return s.FixtureSource.Run(ctx, name, args...)
}

func TestToolCapsReadsStderrHelp(t *testing.T) {
	resetToolCapsMem()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "bin", "agy"), "", 0o755)
	writeFile(t, filepath.Join(dir, "cmd", "agy.__version.out"), "1.5.8\n", 0o644)
	writeFile(t, filepath.Join(dir, "cmd", "agy.__help.out"), "  --print   Run a single prompt non-interactively\n", 0o644)
	facts := map[string]string{}
	collectToolCaps(context.Background(), stderrHelpSource{FixtureSource{Dir: dir}}, toolOpts(""), time.Now(), facts)
	if facts["tool.agy.headless"] != "yes" {
		t.Fatalf("agy headless = %q, want yes (help on stderr)", facts["tool.agy.headless"])
	}
}

// logNoiseSource is the agy launcher on studio-host-6: its stdout carries the
// version, its stderr carries JSON log lines with timestamps first.
type logNoiseSource struct {
	FixtureSource
	stdoutVersion string
	combined      string // "" = the default noisy log then 1.5.8
}

const noisyLog = `{"time":"2026-11-13T08:08:54.209952465-08:00","level":"INFO","msg":"x"}` + "\n"

func (s logNoiseSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if len(args) > 0 && args[0] == "--version" {
		return []byte(s.stdoutVersion), nil
	}
	return s.FixtureSource.Run(ctx, name, args...)
}

func (s logNoiseSource) RunCombined(ctx context.Context, name string, args ...string) ([]byte, error) {
	if len(args) > 0 && args[0] == "--version" {
		if s.combined != "" {
			return []byte(s.combined), nil
		}
		return []byte("time=08:08:54.209952465-08:00 starting\n" + noisyLog + "1.5.8\n"), nil
	}
	return s.FixtureSource.Run(ctx, name, args...)
}

func TestToolCapsVersionIgnoresStderrLogNoise(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "bin", "agy"), "", 0o755)
	writeFile(t, filepath.Join(dir, "cmd", "agy.__help.out"), "  --print\n", 0o644)
	// stdout has the version: stderr is never consulted for it.
	resetToolCapsMem()
	facts := map[string]string{}
	collectToolCaps(context.Background(), logNoiseSource{FixtureSource{Dir: dir}, "1.5.8\n", "notice: 9.9.9 is available\n1.5.8\n"}, toolOpts(""), time.Now(), facts)
	if facts["tool.agy.version"] != "1.5.8" {
		t.Fatalf("agy version = %q, want 1.5.8", facts["tool.agy.version"])
	}
	// stdout empty: the combined fallback finds the version past a JSON log
	// line and a key=value line whose clock time must not parse as one.
	resetToolCapsMem()
	facts = map[string]string{}
	collectToolCaps(context.Background(), logNoiseSource{FixtureSource{Dir: dir}, "", ""}, toolOpts(""), time.Now(), facts)
	if v := facts["tool.agy.version"]; v != "1.5.8" {
		t.Fatalf("fallback version = %q, want 1.5.8 (facts %v)", v, facts)
	}
}

// TestToolCapsOldParserEntryIgnored: an entry cached by an older parser for the
// unchanged binary is not re-published (studio-host-6 kept a v1 agy version of
// "36.852017589-08" after the v2 fix was deployed).
func TestToolCapsOldParserEntryIgnored(t *testing.T) {
	resetToolCapsMem()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "bin", "agy"), "", 0o755)
	writeFile(t, filepath.Join(dir, "cmd", "agy.__version.out"), "1.5.8\n", 0o644)
	writeFile(t, filepath.Join(dir, "cmd", "agy.__help.out"), "  --print\n", 0o644)
	fi, err := os.Stat(filepath.Join(dir, "bin", "agy"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	v1Key := "/bin/agy|" + strconv.FormatInt(fi.Size(), 10) + "|" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
	cache := filepath.Join(t.TempDir(), "toolcaps.json")
	b, _ := json.Marshal(map[string]toolCapEntry{"agy": {Key: v1Key, At: now.Add(-time.Minute), OK: true, Version: "36.852017589-08", Headless: ToolYes}})
	writeFile(t, cache, string(b), 0o600)
	facts := map[string]string{}
	collectToolCaps(context.Background(), FixtureSource{Dir: dir}, toolOpts(cache), now, facts)
	if facts["tool.agy.version"] != "1.5.8" {
		t.Fatalf("agy version = %q, want 1.5.8 (old-parser cache entry re-published)", facts["tool.agy.version"])
	}
}
