package probe

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// canarySource serves agy --version/--help from a FixtureSource and answers
// `agy models` with out and err; it counts the models calls.
type canarySource struct {
	FixtureSource
	out   string
	err   error
	calls *int64
}

func (c canarySource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if filepath.Base(name) == "agy" && len(args) == 1 && args[0] == "models" {
		atomic.AddInt64(c.calls, 1)
		return []byte(c.out), c.err
	}
	return c.FixtureSource.Run(ctx, name, args...)
}

func agyFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "bin", "agy"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(dir, "cmd", "agy.__version.out"), "1.5.8\n", 0o644)
	writeFile(t, filepath.Join(dir, "cmd", "agy.__help.out"), "  --print  Run a single prompt\n", 0o644)
	return dir
}

const agyModelsOut = "Fetching available models...\n" +
	`{"time":"2026-11-13T08:08:54.2-08:00","level":"INFO","msg":"auth"}` + "\n" +
	"gemini-4-carbon-high\tGemini 4 Carbon (High)\n" +
	"gemini-4-flash\tGemini 4 Flash\n" +
	"claude-opus-5-5-high\tClaude Opus 5.5 (High)\n"

func TestAgyCanaryOK(t *testing.T) {
	resetToolCapsMem()
	var calls int64
	src := canarySource{FixtureSource{Dir: agyFixture(t)}, agyModelsOut, nil, &calls}
	now := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	facts := map[string]string{}
	collectToolCaps(context.Background(), src, toolOpts(""), now, facts)
	want := map[string]string{"tool.agy.canary": "ok", "tool.agy.canary_at": "2026-11-13T16:00:00Z", "tool.agy.models": "3", "tool.agy.default_model": "yes"}
	for k, v := range want {
		if facts[k] != v {
			t.Errorf("%s = %q, want %q (facts %v)", k, facts[k], v, facts)
		}
	}
	if _, ok := facts["tool.agy.canary_reason"]; ok {
		t.Errorf("canary_reason on ok")
	}
	for _, n := range []string{"claude", "codex", "cline"} {
		if _, ok := facts["tool."+n+".canary"]; ok {
			t.Errorf("%s has a canary", n)
		}
	}
	// Inside ToolCanaryTTL the cached result is republished without a run.
	facts = map[string]string{}
	collectToolCaps(context.Background(), src, toolOpts(""), now.Add(ToolCanaryTTL-time.Minute), facts)
	if calls != 1 || facts["tool.agy.canary_at"] != "2026-11-13T16:00:00Z" {
		t.Fatalf("calls=%d facts=%v", calls, facts)
	}
	collectToolCaps(context.Background(), src, toolOpts(""), now.Add(ToolCanaryTTL+time.Minute), map[string]string{})
	if calls != 2 {
		t.Fatalf("canary not rerun past ToolCanaryTTL: calls=%d", calls)
	}
}

func TestAgyCanaryNoDefaultModel(t *testing.T) {
	resetToolCapsMem()
	var calls int64
	out := strings.Replace(agyModelsOut, "gemini-4-carbon-high", "gemini-4-lite", 1)
	src := canarySource{FixtureSource{Dir: agyFixture(t)}, out, nil, &calls}
	facts := map[string]string{}
	collectToolCaps(context.Background(), src, toolOpts(""), time.Now(), facts)
	if facts["tool.agy.canary"] != "ok" || facts["tool.agy.default_model"] != "no" {
		t.Fatalf("facts = %v", facts)
	}
}

func TestAgyCanaryFailReasons(t *testing.T) {
	cases := map[string]struct {
		out    string
		err    error
		reason string
	}{
		"auth":      {"Error: please sign in again\n", errors.New("exit status 1"), "auth"},
		"quota":     {"RESOURCE_EXHAUSTED: quota exceeded\n", errors.New("exit status 1"), "quota"},
		"network":   {"dial tcp: lookup x: no such host\n", errors.New("exit status 1"), "network"},
		"other":     {"panic: boom\n", errors.New("exit status 2"), "other"},
		"no models": {"Fetching available models...\n", nil, "no-models"},
		// a JSON log line mentioning auth must not classify the failure.
		"json noise": {`{"msg":"auth token refreshed"}` + "\npanic: boom\n", errors.New("exit status 2"), "other"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			resetToolCapsMem()
			var calls int64
			src := canarySource{FixtureSource{Dir: agyFixture(t)}, c.out, c.err, &calls}
			now := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
			facts := map[string]string{}
			collectToolCaps(context.Background(), src, toolOpts(""), now, facts)
			if facts["tool.agy.canary"] != "fail" || facts["tool.agy.canary_reason"] != c.reason {
				t.Fatalf("facts = %v, want fail/%s", facts, c.reason)
			}
			if _, ok := facts["tool.agy.models"]; ok {
				t.Errorf("models on fail")
			}
			// A failure is retried after ToolCapsFailTTL, not ToolCanaryTTL.
			collectToolCaps(context.Background(), src, toolOpts(""), now.Add(ToolCapsFailTTL+time.Minute), map[string]string{})
			if calls != 2 {
				t.Errorf("failed canary not retried after ToolCapsFailTTL: calls=%d", calls)
			}
		})
	}
}

func TestAgyCanarySkippedWithoutHeadless(t *testing.T) {
	resetToolCapsMem()
	dir := agyFixture(t)
	writeFile(t, filepath.Join(dir, "cmd", "agy.__help.out"), "usage: agy\n", 0o644)
	var calls int64
	facts := map[string]string{}
	collectToolCaps(context.Background(), canarySource{FixtureSource{Dir: dir}, agyModelsOut, nil, &calls}, toolOpts(""), time.Now(), facts)
	if calls != 0 || facts["tool.agy.canary"] != "" {
		t.Fatalf("canary ran for a non-headless agy: calls=%d facts=%v", calls, facts)
	}
}

func TestAgyCanaryCancelledNotCached(t *testing.T) {
	resetToolCapsMem()
	var calls int64
	src := canarySource{FixtureSource{Dir: agyFixture(t)}, agyModelsOut, nil, &calls}
	// Warm the version/help cache, then cancel: no canary may be recorded.
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	toolCapsMu.Lock()
	toolCapsMem[""] = map[string]toolCapEntry{}
	toolCapsMu.Unlock()
	cancel()
	facts := map[string]string{}
	collectToolCaps(ctx, src, toolOpts(""), now, facts)
	if facts["tool.agy.canary"] != "" {
		t.Fatalf("a cancelled probe published a canary: %v", facts)
	}
}

func TestToolCapsCacheDropsBadCanary(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "toolcaps.json")
	writeFile(t, p, `{"agy":{"key":"k","at":"2026-11-13T16:00:00Z","ok":true,"version":"1.5.8","headless":"yes",`+
		`"canary_at":"2026-11-13T16:00:00Z","canary":"ok","models":3,"default_model":"maybe"}}`, 0o600)
	e := readToolCapsCache(p)["agy"]
	if !e.CanaryAt.IsZero() || e.Canary != "" || e.Version != "1.5.8" {
		t.Fatalf("bad canary kept or entry lost: %+v", e)
	}
}
