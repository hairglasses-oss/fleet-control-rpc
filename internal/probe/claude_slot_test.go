package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The addresses below are synthetic (.invalid is reserved) and assembled at
// run time, so no address literal sits in a fixture.
func testEmail() string { return "Some.Body" + "@" + "example.invalid" }

func wantSHA8(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(sum[:])[:8]
}

// fakeRun serves canned `auth status` results and counts invocations; it never
// executes anything.
type fakeRun struct {
	FixtureSource
	calls   []string
	results map[string]fakeResult // by binary name
}

type fakeResult struct {
	out string
	err error
}

func (f *fakeRun) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	r, ok := f.results[name]
	if !ok {
		return nil, exec.ErrNotFound
	}
	return []byte(r.out), r.err
}

// slotEnv builds a temp HOME under a fixture root and an Options bound to it.
func slotEnv(t *testing.T, extra map[string]string) (*fakeRun, Options, string) {
	t.Helper()
	dir := t.TempDir()
	home := "/home/" + strings.ReplaceAll(t.Name(), "/", "_")
	if err := os.MkdirAll(filepath.Join(dir, home), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fakeRun{FixtureSource: FixtureSource{Dir: dir}, results: map[string]fakeResult{}}
	o := Options{Getenv: func(k string) string {
		if k == "HOME" {
			return home
		}
		return extra[k]
	}}
	return f, o, filepath.Join(dir, home)
}

func collectSlot(t *testing.T, f Source, o Options, now time.Time) map[string]string {
	t.Helper()
	facts := map[string]string{}
	collectClaudeSlot(context.Background(), f, o, now, facts)
	return facts
}

var t0 = time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)

func TestClaudeSlotAuthStatus(t *testing.T) {
	cases := []struct {
		name       string
		results    map[string]fakeResult
		wantMethod string
		wantSHA    string
		wantSrc    string
		wantCalls  int
	}{
		{
			"claude-real with email",
			map[string]fakeResult{"claude-real": {out: `{"loggedIn":true,"email":" ` + testEmail() + ` ","authMethod":"claude.ai"}`}},
			"claude.ai", wantSHA8(testEmail()), ClaudeSrcAuthStatus, 1,
		},
		{
			"falls back to claude when claude-real is absent",
			map[string]fakeResult{"claude": {out: `{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}`}},
			"oauth_token", "", ClaudeSrcAuthStatus, 2,
		},
		{
			"not logged in does not answer",
			map[string]fakeResult{"claude-real": {out: `{"loggedIn":false}`}},
			"", "", ClaudeSrcUnknown, 1,
		},
		{
			"garbage does not answer",
			map[string]fakeResult{"claude-real": {out: `not json`}},
			"", "", ClaudeSrcUnknown, 1,
		},
		{
			"command failure does not answer and does not fall back",
			map[string]fakeResult{"claude-real": {err: errors.New("exit 1")}, "claude": {out: `{"loggedIn":true,"authMethod":"x"}`}},
			"", "", ClaudeSrcUnknown, 1,
		},
		{
			"hostile method is dropped",
			map[string]fakeResult{"claude-real": {out: `{"loggedIn":true,"email":"` + testEmail() + `","authMethod":"a b;rm"}`}},
			"", wantSHA8(testEmail()), ClaudeSrcAuthStatus, 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, o, _ := slotEnv(t, nil)
			f.results = c.results
			facts := collectSlot(t, f, o, t0)
			if facts[FactClaudeAuthMethod] != c.wantMethod || facts[FactClaudeEmailSHA8] != c.wantSHA || facts[FactClaudeSource] != c.wantSrc {
				t.Fatalf("facts %v", facts)
			}
			if len(f.calls) != c.wantCalls {
				t.Fatalf("calls %v", f.calls)
			}
			if got := facts[FactClaudeObservedAt]; got != "2026-11-10T09:00:00Z" {
				t.Fatalf("observed_at %q", got)
			}
			blob, _ := json.Marshal(facts)
			if strings.Contains(strings.ToLower(string(blob)), "example.invalid") || strings.Contains(string(blob), "Some.Body") {
				t.Fatalf("email leaked into facts: %s", blob)
			}
		})
	}
}

func TestClaudeSlotAuthStatusCachedFor15Minutes(t *testing.T) {
	f, o, _ := slotEnv(t, nil)
	f.results["claude-real"] = fakeResult{out: `{"loggedIn":true,"email":"` + testEmail() + `","authMethod":"claude.ai"}`}
	collectSlot(t, f, o, t0)
	again := collectSlot(t, f, o, t0.Add(14*time.Minute))
	if len(f.calls) != 1 {
		t.Fatalf("ran again inside the TTL: %v", f.calls)
	}
	if again[FactClaudeObservedAt] != "2026-11-10T09:00:00Z" || again[FactClaudeSource] != ClaudeSrcAuthStatus {
		t.Fatalf("cached facts %v", again)
	}
	collectSlot(t, f, o, t0.Add(15*time.Minute))
	if len(f.calls) != 2 {
		t.Fatalf("did not re-run after the TTL: %v", f.calls)
	}
}

func TestClaudeSlotFailureIsCachedToo(t *testing.T) {
	f, o, _ := slotEnv(t, nil)
	f.results["claude-real"] = fakeResult{err: errors.New("exit 1")}
	collectSlot(t, f, o, t0)
	collectSlot(t, f, o, t0.Add(time.Minute))
	collectSlot(t, f, o, t0.Add(2*time.Minute))
	if len(f.calls) != 1 {
		t.Fatalf("failing auth status re-run every tick: %v", f.calls)
	}
}

func TestClaudeSlotCacheFile(t *testing.T) {
	f, o, _ := slotEnv(t, nil)
	f.results["claude-real"] = fakeResult{out: `{"loggedIn":true,"email":"` + testEmail() + `","authMethod":"claude.ai"}`}
	o.ClaudeAuthCache = filepath.Join(t.TempDir(), "sub", "claude-auth.json")
	collectSlot(t, f, o, t0)
	b, err := os.ReadFile(o.ClaudeAuthCache)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(b)), "example.invalid") {
		t.Fatalf("cache file holds the email: %s", b)
	}
	if fi, _ := os.Stat(o.ClaudeAuthCache); fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache mode %v", fi.Mode())
	}
	// A second probe process (empty in-memory cache) reuses the file.
	authMu.Lock()
	delete(authCache, o.getenv("HOME"))
	authMu.Unlock()
	facts := collectSlot(t, f, o, t0.Add(time.Minute))
	if len(f.calls) != 1 || facts[FactClaudeEmailSHA8] != wantSHA8(testEmail()) {
		t.Fatalf("calls %v facts %v", f.calls, facts)
	}
}

func TestClaudeSlotTimeoutBound(t *testing.T) {
	f, o, _ := slotEnv(t, nil)
	var deadline time.Time
	src := deadlineSource{fakeRun: f, got: &deadline}
	facts := map[string]string{}
	start := time.Now()
	collectClaudeSlot(context.Background(), src, o, t0, facts)
	if deadline.IsZero() || deadline.Sub(start) > 6*time.Second {
		t.Fatalf("auth status ran without a ~5 s deadline: %v", deadline)
	}
}

type deadlineSource struct {
	*fakeRun
	got *time.Time
}

func (d deadlineSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if dl, ok := ctx.Deadline(); ok {
		*d.got = dl
	}
	return d.fakeRun.Run(ctx, name, args...)
}

func TestClaudeSlotLowerSources(t *testing.T) {
	t.Run("install record: unreadable record answers with no slot", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		// A directory stands in for the record: it exists but cannot be read.
		if err := os.MkdirAll(filepath.Join(home, ".config/claude/oauth-token.install-record"), 0o755); err != nil {
			t.Fatal(err)
		}
		facts := collectSlot(t, f, o, t0)
		if facts[FactClaudeSource] != ClaudeSrcInstallRec || facts[FactClaudeForced] != "false" || facts[FactClaudeSlot] != "" || facts[FactClaudeSlotSource] != "" {
			t.Fatalf("facts %v", facts)
		}
	})
	recBody := func(slot string) string {
		return `{"slot": "` + slot + `", "sha16": "f00dfeedf00dfeed", "installed_at": 1762790000, "backup": null, "preexisting": false}`
	}
	t.Run("install record: slot key is published, fingerprint is not", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		mustWrite(t, filepath.Join(home, ".config/claude/oauth-token.install-record"), recBody("acct-03"))
		facts := collectSlot(t, f, o, t0)
		if facts[FactClaudeSource] != ClaudeSrcInstallRec || facts[FactClaudeSlot] != "acct-03" || facts[FactClaudeSlotSource] != SlotSrcInstallRecord {
			t.Fatalf("facts %v", facts)
		}
		blob, _ := json.Marshal(facts)
		if strings.Contains(string(blob), "f00dfeed") {
			t.Fatalf("fingerprint leaked: %s", blob)
		}
	})
	t.Run("install record: hostile, oversized or non-JSON record names no slot", func(t *testing.T) {
		for _, body := range []string{recBody("a b;rm"), recBody(strings.Repeat("x", 49)), "not json", `{"slot":"acct-03","pad":"` + strings.Repeat("p", maxInstallRecord) + `"}`} {
			f, o, home := slotEnv(t, nil)
			mustWrite(t, filepath.Join(home, ".config/claude/oauth-token.install-record"), body)
			facts := collectSlot(t, f, o, t0)
			if facts[FactClaudeSource] != ClaudeSrcInstallRec || facts[FactClaudeSlot] != "" || facts[FactClaudeSlotSource] != "" {
				t.Fatalf("body %.40q: facts %v", body, facts)
			}
		}
	})
	t.Run("install record: a FIFO is never opened", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		rec := filepath.Join(home, ".config/claude/oauth-token.install-record")
		if err := os.MkdirAll(filepath.Dir(rec), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(rec, 0o600); err != nil {
			t.Skipf("mkfifo: %v", err)
		}
		done := make(chan map[string]string, 1)
		go func() { done <- collectSlot(t, f, o, t0) }()
		select {
		case facts := <-done:
			if facts[FactClaudeSource] != ClaudeSrcInstallRec || facts[FactClaudeSlot] != "" {
				t.Fatalf("facts %v", facts)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("collectClaudeSlot blocked on a FIFO install record")
		}
	})
	t.Run("acct token: CLAUDE_CONFIG_DIR slot needs a regular token file", func(t *testing.T) {
		f, o, home := slotEnv(t, map[string]string{"CLAUDE_CONFIG_DIR": "/home/x/.claude-acct/acct-02"})
		if err := os.MkdirAll(filepath.Join(home, ".claude-acct/acct-02/oauth-token"), 0o755); err != nil {
			t.Fatal(err)
		}
		if facts := collectSlot(t, f, o, t0); facts[FactClaudeSlot] != "" || facts[FactClaudeSource] != ClaudeSrcUnknown {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("auth status answers: slot from the record, provenance kept", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		f.results["claude-real"] = fakeResult{out: `{"loggedIn":true,"authMethod":"oauth_token"}`}
		mustWrite(t, filepath.Join(home, ".config/claude/oauth-token.install-record"), recBody("acct-01"))
		facts := collectSlot(t, f, o, t0)
		if facts[FactClaudeSource] != ClaudeSrcAuthStatus || facts[FactClaudeSlot] != "acct-01" || facts[FactClaudeSlotSource] != SlotSrcInstallRecord {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("auth status answers: CLAUDE_CONFIG_DIR wins over the record", func(t *testing.T) {
		f, o, home := slotEnv(t, map[string]string{"CLAUDE_CONFIG_DIR": "/home/x/.claude-acct/acct-05"})
		f.results["claude-real"] = fakeResult{out: `{"loggedIn":true,"authMethod":"oauth_token"}`}
		mustWrite(t, filepath.Join(home, ".config/claude/oauth-token.install-record"), recBody("acct-01"))
		facts := collectSlot(t, f, o, t0)
		if facts[FactClaudeSlot] != "acct-05" || facts[FactClaudeSlotSource] != SlotSrcConfigDir {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("force marker", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		mustWrite(t, filepath.Join(home, ".config/claude/force-setup-token"), "")
		facts := collectSlot(t, f, o, t0)
		if facts[FactClaudeSource] != ClaudeSrcForceMarker || facts[FactClaudeForced] != "true" {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("force marker override path", func(t *testing.T) {
		f, o, home := slotEnv(t, map[string]string{"HG_CLAUDE_FORCE_MARKER": "/elsewhere/marker"})
		mustWrite(t, filepath.Join(home, ".config/claude/force-setup-token"), "") // default path is ignored
		if facts := collectSlot(t, f, o, t0); facts[FactClaudeForced] != "false" {
			t.Fatalf("facts %v", facts)
		}
		mustWrite(t, filepath.Join(f.Dir, "elsewhere/marker"), "")
		authMu.Lock()
		delete(authCache, o.getenv("HOME"))
		authMu.Unlock()
		if facts := collectSlot(t, f, o, t0); facts[FactClaudeForced] != "true" {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("forced is reported alongside an answering source", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		f.results["claude-real"] = fakeResult{out: `{"loggedIn":true,"authMethod":"oauth_token"}`}
		mustWrite(t, filepath.Join(home, ".config/claude/force-setup-token"), "")
		facts := collectSlot(t, f, o, t0)
		if facts[FactClaudeSource] != ClaudeSrcAuthStatus || facts[FactClaudeForced] != "true" {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("acct token: single slot is named, file never read", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		mustWrite(t, filepath.Join(home, ".claude-acct/acct-03/oauth-token"), "")
		facts := collectSlot(t, f, o, t0)
		if facts[FactClaudeSource] != ClaudeSrcAcctTokenStat || facts[FactClaudeSlot] != "acct-03" || facts[FactClaudeSlotSource] != SlotSrcAcctTokenStat {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("acct token: two slots are ambiguous", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		mustWrite(t, filepath.Join(home, ".claude-acct/acct-01/oauth-token"), "")
		mustWrite(t, filepath.Join(home, ".claude-acct/acct-02/oauth-token"), "")
		if facts := collectSlot(t, f, o, t0); facts[FactClaudeSource] != ClaudeSrcUnknown || facts[FactClaudeSlot] != "" {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("acct token: CLAUDE_CONFIG_DIR picks among several", func(t *testing.T) {
		f, o, home := slotEnv(t, nil)
		o.Getenv = func(k string) string {
			switch k {
			case "HOME":
				return "/home/" + strings.ReplaceAll(t.Name(), "/", "_")
			case "CLAUDE_CONFIG_DIR":
				return "/home/x/.claude-acct/acct-02"
			}
			return ""
		}
		mustWrite(t, filepath.Join(home, ".claude-acct/acct-01/oauth-token"), "")
		mustWrite(t, filepath.Join(home, ".claude-acct/acct-02/oauth-token"), "")
		facts := collectSlot(t, f, o, t0)
		if facts[FactClaudeSource] != ClaudeSrcAcctTokenStat || facts[FactClaudeSlot] != "acct-02" {
			t.Fatalf("facts %v", facts)
		}
	})
	t.Run("nothing answers", func(t *testing.T) {
		f, o, _ := slotEnv(t, nil)
		facts := collectSlot(t, f, o, t0)
		want := map[string]string{
			FactClaudeSlot: "", FactClaudeSlotSource: "", FactClaudeAuthMethod: "", FactClaudeEmailSHA8: "", FactClaudeForced: "false",
			FactClaudeSource: "unknown", FactClaudeObservedAt: "2026-11-10T09:00:00Z",
		}
		if fmt.Sprint(facts) != fmt.Sprint(want) {
			t.Fatalf("facts %v want %v", facts, want)
		}
	})
}

func TestSlotFromConfigDir(t *testing.T) {
	for in, want := range map[string]string{
		"/var/lib/fleet/.claude-acct/acct-01":  "acct-01",
		"/var/lib/fleet/.claude-acct/acct-01/": "acct-01",
		"/var/lib/fleet/.claude":               "",
		"/var/lib/fleet/.claude-acct":          "",
		"":                                     "",
		"/var/lib/fleet/.claude-acct/a b":      "",
	} {
		if got := slotFromConfigDir(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}
