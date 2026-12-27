package probe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// gateSource serves codex --version/--help from a FixtureSource and answers the
// usage gate (python3 -I <gate> --codex-bin <raw>) with out and err, recording
// each argv. It never starts python or codex.
type gateSource struct {
	FixtureSource
	out   string
	err   error
	mu    *sync.Mutex
	calls *[][]string
}

func (g gateSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "python3" {
		g.mu.Lock()
		*g.calls = append(*g.calls, append([]string{name}, args...))
		g.mu.Unlock()
		return []byte(g.out), g.err
	}
	return g.FixtureSource.Run(ctx, name, args...)
}

func newGate(t *testing.T, dir, out string, err error) (gateSource, *[][]string) {
	t.Helper()
	calls := &[][]string{}
	return gateSource{FixtureSource{Dir: dir}, out, err, &sync.Mutex{}, calls}, calls
}

// exitErr is a real *exec.ExitError with the given code.
func exitErr(t *testing.T, code string) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+code).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("sh exit %s gave %v", code, err)
	}
	return err
}

// codexFixture builds: /bin/codex -> ../scripts/hg-codex-launch.sh (the launcher),
// /scripts/lib/hg-codex-usage-gate.py (the gate) and /real/codex (the raw binary,
// named by CODEX_REAL_BIN).
func codexFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "scripts", "hg-codex-launch.sh"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(dir, "scripts", "lib", codexGateName), "# gate\n", 0o644)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../scripts/hg-codex-launch.sh", filepath.Join(dir, "bin", "codex")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "real", "codex"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(dir, "cmd", "codex.__version.out"), "codex-cli 0.167.2\n", 0o644)
	writeFile(t, filepath.Join(dir, "cmd", "codex.__help.out"), "Commands:\n  exec              Run Codex non-interactively\n", 0o644)
	return dir
}

func codexOpts(cache string, env map[string]string) Options {
	return Options{ToolDirs: []string{"/bin"}, ToolCapsCache: cache, Getenv: func(k string) string { return env[k] }}
}

var realBinEnv = map[string]string{"CODEX_REAL_BIN": "/real/codex"}

const (
	gateAllow  = `{"home_sha8":"deadbeef","used_percent":{"primary":12.0},"resets_at":{"primary":1794000000},"verdict":"ALLOW","reason":"usage available"}` + "\n"
	gateWalled = `{"home_sha8":"deadbeef","used_percent":{"primary":100.0},"resets_at":{"primary":1794000000,"secondary":1794500000},"verdict":"WALLED","reason":"ordinary usage is not allowed (rate limit reached)"}` + "\n"
	gateUnk    = `{"home_sha8":"deadbeef","verdict":"UNKNOWN","reason":"no reply from app-server"}` + "\n"
)

var codexT0 = time.Date(2026, 11, 14, 20, 0, 0, 0, time.UTC)

func codexCanaryKeys(facts map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range facts {
		if strings.HasPrefix(k, "tool.codex.canary") {
			out[k] = v
		}
	}
	return out
}

func TestCodexCanaryOK(t *testing.T) {
	resetToolCapsMem()
	src, calls := newGate(t, codexFixture(t), gateAllow, nil)
	facts := map[string]string{}
	collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0, facts)
	got := codexCanaryKeys(facts)
	if len(got) != 2 || got["tool.codex.canary"] != "ok" || got["tool.codex.canary_at"] != "2026-11-14T20:00:00Z" {
		t.Fatalf("canary facts = %v", got)
	}
	want := []string{"python3", "-I", "/scripts/lib/" + codexGateName, "--codex-bin", "/real/codex"}
	if len(*calls) != 1 || strings.Join((*calls)[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("gate argv = %v, want %v", *calls, want)
	}
	for _, n := range []string{"claude", "agy", "cline"} {
		if _, ok := facts["tool."+n+".canary"]; ok {
			t.Errorf("%s has a canary", n)
		}
	}
	// Inside ToolCanaryTTL the cached result is republished without a run.
	facts = map[string]string{}
	collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0.Add(ToolCanaryTTL-time.Minute), facts)
	if len(*calls) != 1 || facts["tool.codex.canary_at"] != "2026-11-14T20:00:00Z" {
		t.Fatalf("calls=%d facts=%v", len(*calls), facts)
	}
	collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0.Add(ToolCanaryTTL+time.Minute), map[string]string{})
	if len(*calls) != 2 {
		t.Fatalf("canary not rerun past ToolCanaryTTL: calls=%d", len(*calls))
	}
}

func TestCodexCanaryWalledWithResets(t *testing.T) {
	resetToolCapsMem()
	src, calls := newGate(t, codexFixture(t), gateWalled, exitErr(t, "75"))
	facts := map[string]string{}
	collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0, facts)
	wantReset := time.Unix(1794000000, 0).UTC().Format(time.RFC3339)
	got := codexCanaryKeys(facts)
	if got["tool.codex.canary"] != "fail" || got["tool.codex.canary_reason"] != "quota" || got["tool.codex.canary_resets_at"] != wantReset || len(got) != 4 {
		t.Fatalf("canary facts = %v, want fail/quota/%s", got, wantReset)
	}
	// Nothing else from the gate output (no percent, no account hash) leaks.
	for k, v := range facts {
		if strings.Contains(k+v, "deadbeef") || strings.Contains(k, "used") || strings.Contains(v, "rate limit") {
			t.Errorf("gate output leaked into %s=%s", k, v)
		}
	}
	// A failure is retried after ToolCapsFailTTL, not ToolCanaryTTL.
	collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0.Add(ToolCapsFailTTL-time.Minute), map[string]string{})
	if len(*calls) != 1 {
		t.Fatalf("rerun before ToolCapsFailTTL: calls=%d", len(*calls))
	}
	collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0.Add(ToolCapsFailTTL+time.Minute), map[string]string{})
	if len(*calls) != 2 {
		t.Fatalf("failed canary not retried after ToolCapsFailTTL: calls=%d", len(*calls))
	}
}

func TestCodexCanaryWalledWithoutParseableReset(t *testing.T) {
	for name, out := range map[string]string{
		"no resets":      `{"verdict":"WALLED","reason":"x"}` + "\n",
		"secondary only": `{"verdict":"WALLED","resets_at":{"secondary":1794500000}}` + "\n",
		"implausible":    `{"verdict":"WALLED","resets_at":{"primary":5}}` + "\n",
		"not json":       "walled\n",
	} {
		t.Run(name, func(t *testing.T) {
			resetToolCapsMem()
			src, _ := newGate(t, codexFixture(t), out, exitErr(t, "75"))
			facts := map[string]string{}
			collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0, facts)
			if facts["tool.codex.canary"] != "fail" || facts["tool.codex.canary_reason"] != "quota" {
				t.Fatalf("facts = %v", codexCanaryKeys(facts))
			}
			if v, ok := facts["tool.codex.canary_resets_at"]; ok {
				t.Fatalf("canary_resets_at = %q without a parseable primary reset", v)
			}
		})
	}
}

func TestCodexCanaryUnknownPublishesNothing(t *testing.T) {
	cases := map[string]struct {
		out string
		err error
	}{
		"exit 3 unknown":      {gateUnk, exitErr(t, "3")},
		"exit 64 usage":       {"", exitErr(t, "64")},
		"exit 1 crash":        {"Traceback\n", exitErr(t, "1")},
		"not an exit error":   {"", errors.New("fork/exec python3: not found")},
		"deadline in gate":    {"", context.DeadlineExceeded},
		"75 but ALLOW":        {gateAllow, exitErr(t, "75")},
		"exit 0 but WALLED":   {gateWalled, nil},
		"exit 0 but UNKNOWN":  {gateUnk, nil},
		"signal killed (-1)":  {"", exitErr(t, "255")},
		"exit 2 other number": {gateWalled, exitErr(t, "2")},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			resetToolCapsMem()
			src, calls := newGate(t, codexFixture(t), c.out, c.err)
			facts := map[string]string{}
			collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0, facts)
			if got := codexCanaryKeys(facts); len(got) != 0 {
				t.Fatalf("published %v on an undecided gate", got)
			}
			if facts["tool.codex.present"] != "yes" {
				t.Fatalf("presence lost: %v", facts)
			}
			// Throttled: no rerun inside ToolCapsFailTTL, a rerun after it.
			collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0.Add(ToolCapsFailTTL-time.Minute), map[string]string{})
			if len(*calls) != 1 {
				t.Fatalf("undecided gate rerun inside ToolCapsFailTTL: calls=%d", len(*calls))
			}
			collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0.Add(ToolCapsFailTTL+time.Minute), map[string]string{})
			if len(*calls) != 2 {
				t.Fatalf("undecided gate never retried: calls=%d", len(*calls))
			}
		})
	}
}

// A stale fail must not outlive an undecided rerun: UNKNOWN clears it.
func TestCodexCanaryStaleFailClearedByUnknown(t *testing.T) {
	resetToolCapsMem()
	dir := codexFixture(t)
	src, _ := newGate(t, dir, gateWalled, exitErr(t, "75"))
	collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0, map[string]string{})
	src2, _ := newGate(t, dir, gateUnk, exitErr(t, "3"))
	facts := map[string]string{}
	collectToolCaps(context.Background(), src2, codexOpts("", realBinEnv), codexT0.Add(ToolCapsFailTTL+time.Minute), facts)
	if got := codexCanaryKeys(facts); len(got) != 0 {
		t.Fatalf("stale fail still published after UNKNOWN: %v", got)
	}
}

func TestCodexCanaryMissingGateOrBinary(t *testing.T) {
	t.Run("missing gate script", func(t *testing.T) {
		resetToolCapsMem()
		dir := codexFixture(t)
		if err := os.Remove(filepath.Join(dir, "scripts", "lib", codexGateName)); err != nil {
			t.Fatal(err)
		}
		src, calls := newGate(t, dir, gateWalled, exitErr(t, "75"))
		facts := map[string]string{}
		collectToolCaps(context.Background(), src, codexOpts("", realBinEnv), codexT0, facts)
		if len(codexCanaryKeys(facts)) != 0 || len(*calls) != 0 {
			t.Fatalf("canary without a gate: %v calls=%d", codexCanaryKeys(facts), len(*calls))
		}
	})
	t.Run("codex is a plain binary, not the launcher", func(t *testing.T) {
		resetToolCapsMem()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "bin", "codex"), "#!/bin/sh\n", 0o755)
		writeFile(t, filepath.Join(dir, "cmd", "codex.__version.out"), "codex-cli 0.167.2\n", 0o644)
		writeFile(t, filepath.Join(dir, "cmd", "codex.__help.out"), "  exec  x\n", 0o644)
		src, calls := newGate(t, dir, gateWalled, exitErr(t, "75"))
		facts := map[string]string{}
		collectToolCaps(context.Background(), src, codexOpts("", nil), codexT0, facts)
		if len(codexCanaryKeys(facts)) != 0 || len(*calls) != 0 {
			t.Fatalf("canary without a launcher gate: %v", codexCanaryKeys(facts))
		}
	})
	t.Run("no raw binary: CODEX_REAL_BIN unset, nothing but the launcher", func(t *testing.T) {
		resetToolCapsMem()
		src, calls := newGate(t, codexFixture(t), gateWalled, exitErr(t, "75"))
		facts := map[string]string{}
		collectToolCaps(context.Background(), src, codexOpts("", map[string]string{"HOME": "/home/user"}), codexT0, facts)
		if len(codexCanaryKeys(facts)) != 0 || len(*calls) != 0 {
			t.Fatalf("canary with only the launcher on hand: %v calls=%d", codexCanaryKeys(facts), len(*calls))
		}
	})
	t.Run("CODEX_REAL_BIN names the launcher", func(t *testing.T) {
		resetToolCapsMem()
		src, calls := newGate(t, codexFixture(t), gateWalled, exitErr(t, "75"))
		facts := map[string]string{}
		collectToolCaps(context.Background(), src, codexOpts("", map[string]string{"CODEX_REAL_BIN": "/bin/codex"}), codexT0, facts)
		if len(codexCanaryKeys(facts)) != 0 || len(*calls) != 0 {
			t.Fatalf("launcher used as the raw binary: calls=%v", *calls)
		}
	})
	t.Run("CODEX_REAL_BIN unusable", func(t *testing.T) {
		resetToolCapsMem()
		src, calls := newGate(t, codexFixture(t), gateWalled, exitErr(t, "75"))
		facts := map[string]string{}
		collectToolCaps(context.Background(), src, codexOpts("", map[string]string{"CODEX_REAL_BIN": "/nope/codex"}), codexT0, facts)
		if len(codexCanaryKeys(facts)) != 0 || len(*calls) != 0 {
			t.Fatalf("canary with a missing CODEX_REAL_BIN: calls=%v", *calls)
		}
	})
}

func TestCodexCanaryRawBinaryDiscovery(t *testing.T) {
	// No CODEX_REAL_BIN: the mise install is found first; the launcher on PATH
	// (same resolved path) is never taken.
	resetToolCapsMem()
	dir := codexFixture(t)
	writeFile(t, filepath.Join(dir, "srv", "user", ".local", "share", "mise", "installs", "codex", "0.167.2", "bin", "codex"), "#!/bin/sh\n", 0o755)
	src, calls := newGate(t, dir, gateAllow, nil)
	collectToolCaps(context.Background(), src, codexOpts("", map[string]string{"HOME": "/srv/user"}), codexT0, map[string]string{})
	if len(*calls) != 1 || (*calls)[0][4] != "/srv/user/.local/share/mise/installs/codex/0.167.2/bin/codex" {
		t.Fatalf("mise binary not used: %v", *calls)
	}
	// Otherwise the first non-launcher codex on the search path.
	resetToolCapsMem()
	dir = codexFixture(t)
	writeFile(t, filepath.Join(dir, "usr", "bin", "codex"), "#!/bin/sh\n", 0o755)
	src, calls = newGate(t, dir, gateAllow, nil)
	o := codexOpts("", nil)
	o.ToolDirs = []string{"/bin", "/usr/bin"}
	collectToolCaps(context.Background(), src, o, codexT0, map[string]string{})
	if len(*calls) != 1 || (*calls)[0][4] != "/usr/bin/codex" {
		t.Fatalf("PATH binary not used: %v", *calls)
	}
}

func TestCodexCanaryCancelledNotCached(t *testing.T) {
	resetToolCapsMem()
	src, calls := newGate(t, codexFixture(t), gateAllow, nil)
	ctx, cancel := context.WithCancel(context.Background())
	toolCapsMu.Lock()
	toolCapsMem[""] = map[string]toolCapEntry{}
	toolCapsMu.Unlock()
	cancel()
	facts := map[string]string{}
	collectToolCaps(ctx, src, codexOpts("", realBinEnv), codexT0, facts)
	if len(codexCanaryKeys(facts)) != 0 {
		t.Fatalf("a cancelled probe published a canary: %v", facts)
	}
	toolCapsMu.Lock()
	e := toolCapsMem[""]["codex"]
	toolCapsMu.Unlock()
	if !e.CanaryAt.IsZero() || !e.CanaryTryAt.IsZero() {
		t.Fatalf("a cancelled run was cached: %+v", e)
	}
	_ = calls
}

func TestCodexCanaryCachePersists(t *testing.T) {
	resetToolCapsMem()
	cache := filepath.Join(t.TempDir(), "toolcaps.json")
	dir := codexFixture(t)
	src, calls := newGate(t, dir, gateWalled, exitErr(t, "75"))
	collectToolCaps(context.Background(), src, codexOpts(cache, realBinEnv), codexT0, map[string]string{})
	// A fresh process (empty memory) reads the file and does not rerun the gate.
	resetToolCapsMem()
	facts := map[string]string{}
	collectToolCaps(context.Background(), src, codexOpts(cache, realBinEnv), codexT0.Add(time.Minute), facts)
	if len(*calls) != 1 || facts["tool.codex.canary"] != "fail" || facts["tool.codex.canary_resets_at"] == "" {
		t.Fatalf("calls=%d facts=%v", len(*calls), codexCanaryKeys(facts))
	}
}

func TestToolCapsCacheDropsBadCodexCanary(t *testing.T) {
	for name, body := range map[string]string{
		"reason outside the codex vocabulary": `"canary":"fail","canary_reason":"auth"`,
		"models on a codex ok":                `"canary":"ok","models":3`,
		"unparseable reset":                   `"canary":"fail","canary_reason":"quota","canary_resets_at":"soon"`,
	} {
		p := filepath.Join(t.TempDir(), "toolcaps.json")
		writeFile(t, p, `{"codex":{"key":"k","at":"2026-11-14T20:00:00Z","ok":true,"version":"0.167.2","headless":"yes",`+
			`"canary_at":"2026-11-14T20:00:00Z",`+body+`}}`, 0o600)
		e := readToolCapsCache(p)["codex"]
		if !e.CanaryAt.IsZero() || e.Canary != "" || e.CanaryResetsAt != "" || e.Version != "0.167.2" {
			t.Errorf("%s: bad canary kept or entry lost: %+v", name, e)
		}
	}
	// A resets_at on an agy entry is outside agy's vocabulary.
	p := filepath.Join(t.TempDir(), "toolcaps.json")
	writeFile(t, p, `{"agy":{"key":"k","at":"2026-11-14T20:00:00Z","ok":true,"headless":"yes",`+
		`"canary_at":"2026-11-14T20:00:00Z","canary":"fail","canary_reason":"auth","canary_resets_at":"2026-11-14T21:00:00Z"}}`, 0o600)
	if e := readToolCapsCache(p)["agy"]; !e.CanaryAt.IsZero() {
		t.Errorf("agy kept a canary_resets_at: %+v", e)
	}
}
