package probe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var gsNow = time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

const (
	gsShaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	gsShaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeGit serves canned answers per git subcommand and records every call.
type fakeGit struct {
	mu    sync.Mutex
	calls [][]string
	envs  [][]string
	// h returns stdout, stderr, err for the subcommand (args after the -C/-c prefix).
	h func(sub []string) (string, string, error)
}

func (f *fakeGit) run(_ context.Context, env []string, args ...string) (string, string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.envs = append(f.envs, env)
	f.mu.Unlock()
	return f.h(args[6:])
}

func (f *fakeGit) count(sub string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c[6] == sub {
			n++
		}
	}
	return n
}

// healthyGit answers every command as a repo that is 4 behind and 1 ahead.
func healthyGit(remote string, lsErr string) *fakeGit {
	return &fakeGit{h: func(sub []string) (string, string, error) {
		switch sub[0] {
		case "rev-parse":
			switch sub[1] {
			case "--is-inside-work-tree":
				return "true\n", "", nil
			case "--verify":
				if sub[len(sub)-1] == "HEAD" {
					return gsShaA + "\n", "", nil
				}
				return gsShaB + "\n", "", nil
			}
		case "symbolic-ref":
			return "main\n", "", nil
		case "rev-list":
			return "1\t4\n", "", nil
		case "status":
			return " M a\n?? b\n", "", nil
		case "reflog":
			return strconv.FormatInt(gsNow.Add(-3*time.Hour).Unix(), 10) + "\n", "", nil
		case "ls-remote":
			if lsErr != "" {
				return "", lsErr, errors.New("exit status 128")
			}
			return remote + "\trefs/heads/main\n", "", nil
		}
		return "", "unexpected " + strings.Join(sub, " "), errors.New("unexpected")
	}}
}

func gsRun(t *testing.T, g GitSyncOptions, now time.Time) map[string]string {
	t.Helper()
	facts := map[string]string{}
	runGitSync(context.Background(), g, func(k string) string {
		if k == "HOME" {
			return "/h"
		}
		return ""
	}, func() time.Time { return now }, now, facts)
	return facts
}

// rowOf parses a gitsync.checkout.<i> fact value.
func rowOf(t *testing.T, facts map[string]string, i int) map[string]string {
	t.Helper()
	raw, ok := facts[factGSRowPrefix+strconv.Itoa(i)]
	if !ok {
		t.Fatalf("no row %d in %v", i, facts)
	}
	m := map[string]string{}
	for _, w := range strings.Fields(raw) {
		k, v, ok := strings.Cut(w, "=")
		if !ok {
			t.Fatalf("bad word %q in %q", w, raw)
		}
		m[k] = v
	}
	return m
}

func mkdirs(t *testing.T, names ...string) []string {
	t.Helper()
	root := t.TempDir()
	var out []string
	for _, n := range names {
		p := filepath.Join(root, n)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestGitSyncRowAndFetchWait(t *testing.T) {
	paths := mkdirs(t, "claude-tools")
	g := healthyGit(gsShaB, "")
	f := gsRun(t, GitSyncOptions{Checkouts: paths, Git: g.run, Wait: true, Cache: &GitSyncCache{}, Build: "abc123"}, gsNow)
	if f[factGSState] != "observed" || f[factGSCount] != "1" || f[factGSBuild] != "abc123" || f[factGSObservedAt] != gsNow.Format(time.RFC3339) {
		t.Fatalf("block facts: %v", f)
	}
	r := rowOf(t, f, 0)
	want := map[string]string{
		"name": "claude-tools", "state": "ok", "head": gsShaA, "origin_main": gsShaB,
		"behind": "4", "ahead": "1", "branch": "main", "dirty": "2", "origin_main_age_s": "10800",
		"fetch": "ok", "remote_main": gsShaB, "fetch_timeout_s": "15", "observed_at": gsNow.Format(time.RFC3339),
	}
	for k, v := range want {
		if r[k] != v {
			t.Errorf("%s = %q, want %q (row %v)", k, r[k], v, r)
		}
	}
	if r["fetch_elapsed_ms"] == "-" || r["fetch_at"] == "-" {
		t.Errorf("fetch_probe must carry elapsed and its own time: %v", r)
	}
	if strings.Contains(f[factGSRowPrefix+"0"], filepath.Dir(paths[0])) {
		t.Errorf("the checkout path leaked into the fact")
	}
}

func TestGitSyncDaemonModeIsPendingThenCached(t *testing.T) {
	paths := mkdirs(t, "webapp")
	g := healthyGit(gsShaB, "")
	cache := &GitSyncCache{}
	opt := GitSyncOptions{Checkouts: paths, Git: g.run, Cache: cache}
	// Hold ls-remote until released so the first report cannot see its result.
	release := make(chan struct{})
	inner := g.h
	g.h = func(sub []string) (string, string, error) {
		if sub[0] == "ls-remote" {
			<-release
		}
		return inner(sub)
	}
	r := rowOf(t, gsRun(t, opt, gsNow), 0)
	if r["fetch"] != "pending" || r["fetch_at"] != "-" || r["fetch_elapsed_ms"] != "-" {
		t.Fatalf("first daemon report must be pending, not a verdict: %v", r)
	}
	close(release)
	cache.wg.Wait()
	r = rowOf(t, gsRun(t, opt, gsNow.Add(time.Minute)), 0)
	if r["fetch"] != "ok" || r["remote_main"] != gsShaB {
		t.Fatalf("second report: %v", r)
	}
	if n := g.count("ls-remote"); n != 1 {
		t.Fatalf("ls-remote ran %d times within the cadence, want 1", n)
	}
}

func TestGitSyncLsRemoteAtMostOncePerTenMinutes(t *testing.T) {
	paths := mkdirs(t, "scripts")
	g := healthyGit(gsShaB, "")
	opt := GitSyncOptions{Checkouts: paths, Git: g.run, Wait: true, Cache: &GitSyncCache{}}
	gsRun(t, opt, gsNow)
	gsRun(t, opt, gsNow.Add(9*time.Minute+59*time.Second))
	if n := g.count("ls-remote"); n != 1 {
		t.Fatalf("ls-remote ran %d times inside 10 minutes, want 1", n)
	}
	// The cached verdict keeps its own observation time.
	r := rowOf(t, gsRun(t, opt, gsNow.Add(9*time.Minute+59*time.Second)), 0)
	if r["fetch_at"] != gsNow.Format(time.RFC3339) {
		t.Errorf("cached fetch_at = %s, want the first run's time", r["fetch_at"])
	}
	gsRun(t, opt, gsNow.Add(10*time.Minute+time.Second))
	if n := g.count("ls-remote"); n != 2 {
		t.Fatalf("ls-remote ran %d times after 10 minutes, want 2", n)
	}
}

func TestGitSyncNeverRunsAWriteCommand(t *testing.T) {
	paths := mkdirs(t, "a")
	g := healthyGit(gsShaB, "")
	gsRun(t, GitSyncOptions{Checkouts: paths, Git: g.run, Wait: true, Cache: &GitSyncCache{}}, gsNow)
	allowed := map[string]bool{"rev-parse": true, "symbolic-ref": true, "rev-list": true, "reflog": true, "status": true, "ls-remote": true}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.calls) < 6 {
		t.Fatalf("only %d git calls recorded", len(g.calls))
	}
	for i, c := range g.calls {
		if !allowed[c[6]] {
			t.Errorf("forbidden git subcommand %q: %v", c[6], c)
		}
		if strings.Join(c[2:6], " ") != "-c core.fsmonitor=false -c gc.auto=0" {
			t.Errorf("call %d lacks the fsmonitor/gc guards: %v", i, c)
		}
		if !contains(g.envs[i], "GIT_OPTIONAL_LOCKS=0") {
			t.Errorf("call %d lacks GIT_OPTIONAL_LOCKS=0: %v", i, g.envs[i])
		}
		if c[6] == "ls-remote" {
			if !contains(g.envs[i], "GIT_TERMINAL_PROMPT=0") || !contains(g.envs[i], "GIT_ASKPASS=/bin/false") {
				t.Errorf("ls-remote env %v", g.envs[i])
			}
			if strings.Contains(strings.Join(c, " "), "credential.helper") {
				t.Errorf("ls-remote must not override credential.helper: %v", c)
			}
			if strings.Join(c[6:], " ") != "ls-remote origin refs/heads/main" {
				t.Errorf("ls-remote argv: %v", c)
			}
		}
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestGitSyncAbsentAndNotARepoRowsAreKept(t *testing.T) {
	dirs := mkdirs(t, "plain")
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "nope")
	g := &fakeGit{h: func(sub []string) (string, string, error) {
		return "", "fatal: not a git repository (or any of the parent directories): .git", errors.New("exit status 128")
	}}
	f := gsRun(t, GitSyncOptions{Checkouts: []string{missing, dirs[0], file}, Git: g.run, Wait: true, Cache: &GitSyncCache{}}, gsNow)
	if f[factGSCount] != "3" {
		t.Fatalf("rows dropped: %v", f)
	}
	for i, c := range []struct{ state, reason string }{{"absent", "path_missing"}, {"error", "not_a_repo"}, {"error", "not_a_repo"}} {
		r := rowOf(t, f, i)
		if r["state"] != c.state || r["reason"] != c.reason || r["head"] != "-" || r["behind"] != "-" || r["fetch"] != "-" {
			t.Errorf("row %d = %v, want state %s reason %s with nulls", i, r, c.state, c.reason)
		}
	}
	if n := g.count("ls-remote"); n != 0 {
		t.Errorf("ls-remote ran for a row that is not a repo")
	}
}

func TestGitSyncUnreadableFieldsAreNullNotZero(t *testing.T) {
	paths := mkdirs(t, "a")
	g := healthyGit(gsShaB, "")
	inner := g.h
	g.h = func(sub []string) (string, string, error) {
		switch sub[0] {
		case "status", "rev-list", "reflog":
			return "", "boom", errors.New("exit status 1")
		case "rev-parse":
			if len(sub) > 2 && sub[1] == "--git-path" {
				return "nonexistent/ref", "", nil
			}
		}
		return inner(sub)
	}
	r := rowOf(t, gsRun(t, GitSyncOptions{Checkouts: paths, Git: g.run, Wait: true, Cache: &GitSyncCache{}}, gsNow), 0)
	if r["dirty"] != "-" || r["behind"] != "-" || r["ahead"] != "-" || r["origin_main_age_s"] != "-" {
		t.Fatalf("an unreadable value must be null, got %v", r)
	}
	if r["state"] != "ok" || r["origin_main"] != gsShaB {
		t.Fatalf("row: %v", r)
	}
}

func TestGitSyncOriginMainAgeFallsBackToRefFileMtime(t *testing.T) {
	paths := mkdirs(t, "a")
	ref := filepath.Join(t.TempDir(), "main")
	if err := os.WriteFile(ref, []byte(gsShaB+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mt := gsNow.Add(-90 * time.Minute)
	if err := os.Chtimes(ref, mt, mt); err != nil {
		t.Fatal(err)
	}
	g := healthyGit(gsShaB, "")
	inner := g.h
	g.h = func(sub []string) (string, string, error) {
		if sub[0] == "reflog" {
			return "", "no reflog", errors.New("exit status 128")
		}
		if sub[0] == "rev-parse" && len(sub) > 2 && sub[1] == "--git-path" {
			return ref + "\n", "", nil
		}
		return inner(sub)
	}
	r := rowOf(t, gsRun(t, GitSyncOptions{Checkouts: paths, Git: g.run, Wait: true, Cache: &GitSyncCache{}}, gsNow), 0)
	if r["origin_main_age_s"] != "5400" {
		t.Fatalf("origin_main_age_s = %s, want 5400 from the ref file mtime", r["origin_main_age_s"])
	}
}

func TestClassifyLsRemote(t *testing.T) {
	exit := errors.New("exit status 128")
	cases := []struct {
		name, out, errOut string
		err               error
		timedOut          bool
		verdict, remote   string
	}{
		{name: "ok", out: gsShaB + "\trefs/heads/main\n", verdict: "ok", remote: gsShaB},
		{name: "timeout wins", errOut: "whatever", err: exit, timedOut: true, verdict: "fetch-auth-hang"},
		{name: "auth failed", errOut: "fatal: Authentication failed for 'https://github.com/x/y.git/'", err: exit, verdict: "fetch-auth-failed"},
		{name: "no username", errOut: "fatal: could not read Username for 'https://github.com': terminal prompts disabled", err: exit, verdict: "fetch-auth-failed"},
		{name: "403", errOut: "fatal: unable to access 'https://github.com/x/y.git/': The requested URL returned error: 403", err: exit, verdict: "fetch-auth-failed"},
		{name: "permission denied", errOut: "git@github.com: Permission denied (publickey).", err: exit, verdict: "fetch-auth-failed"},
		{name: "dns", errOut: "fatal: unable to access 'https://github.com/x/y.git/': Could not resolve host: github.com", err: exit, verdict: "network-down"},
		{name: "refused", errOut: "ssh: connect to host github.com port 22: Connection refused", err: exit, verdict: "network-down"},
		{name: "other", errOut: "fatal: something odd happened", err: exit, verdict: "error"},
		{name: "empty ok", out: "", verdict: "error"},
		{name: "wrong ref", out: gsShaB + "\trefs/heads/other\n", verdict: "error"},
		{name: "bad sha", out: "zzz\trefs/heads/main\n", verdict: "error"},
		{name: "no git", err: exec.ErrNotFound, verdict: "error"},
	}
	for _, c := range cases {
		got := classifyLsRemote(c.out, c.errOut, c.err, c.timedOut)
		if got.Verdict != c.verdict || got.RemoteMain != c.remote {
			t.Errorf("%s: got %+v, want verdict %s remote %q", c.name, got, c.verdict, c.remote)
		}
	}
}

func TestGitSafeReasonNeverEchoesURLsOrUserinfo(t *testing.T) {
	in := "fatal: unable to access 'https://" + "user" + ":" + "s3cr3t" + "@github.com/x/y.git/': weird\nsecond line"
	got := gitSafeReason(in)
	for _, bad := range []string{"s3cr3t", "user:", "github.com", "https://", "@", " "} {
		if strings.Contains(got, bad) {
			t.Errorf("reason %q contains %q", got, bad)
		}
	}
	// A URL with no userinfo must go too (the "@" rule does not cover it).
	if r := gitSafeReason("fatal: repository 'https://github.com/org/priv.git/' not found"); strings.Contains(r, "github") || strings.Contains(r, "org") {
		t.Errorf("plain URL leaked: %q", r)
	}
	if strings.Contains(gitSafeReason("git@github.com:org/repo.git: denied"), "github") {
		t.Errorf("scp-style remote leaked")
	}
	if len(gitSafeReason(strings.Repeat("x", 500))) > gitReasonMax || gitSafeReason("  ") != "no_output" {
		t.Errorf("reason bounds")
	}
}

func TestGitSyncCheckoutCapAndDefaults(t *testing.T) {
	var many []string
	for i := 0; i < 12; i++ {
		many = append(many, fmt.Sprintf("/nonexistent/c%d", i))
	}
	f := gsRun(t, GitSyncOptions{Checkouts: many, Git: healthyGit(gsShaB, "").run, Wait: true, Cache: &GitSyncCache{}}, gsNow)
	if f[factGSCount] != "10" || f[factGSDropped] != "2" {
		t.Fatalf("cap: count=%s dropped=%s", f[factGSCount], f[factGSDropped])
	}
	if _, ok := f[factGSRowPrefix+"10"]; ok {
		t.Fatalf("an 11th row was published")
	}
	paths, _ := gitSyncPaths(GitSyncOptions{}, func(k string) string {
		if k == "HOME" {
			return "/home/x"
		}
		return ""
	})
	if len(paths) != 0 {
		t.Fatalf("no setting must mean no checkouts, got %v", paths)
	}
	paths, _ = gitSyncPaths(GitSyncOptions{}, func(k string) string {
		switch k {
		case "HOME":
			return "/home/x"
		case EnvGitSyncCheckouts:
			return "~/a: /abs/b ::"
		}
		return ""
	})
	if strings.Join(paths, ",") != "/home/x/a,/abs/b" {
		t.Fatalf("env override: %v", paths)
	}
}

func TestGitSyncNoCheckoutsIsAnError(t *testing.T) {
	t.Setenv("HOME", "")
	f := map[string]string{}
	runGitSync(context.Background(), GitSyncOptions{Cache: &GitSyncCache{}}, func(string) string { return "" },
		time.Now, gsNow, f)
	if f[factGSState] != "error" || f[factGSReason] != "no_checkouts" {
		t.Fatalf("facts: %v", f)
	}
	if _, ok := f[factGSCount]; ok {
		t.Fatalf("an error block must carry no count: %v", f)
	}
}

func TestGitSyncOnlyRunsAgainstTheLiveSource(t *testing.T) {
	for name, src := range map[string]Source{
		"fixture": FixtureSource{Dir: t.TempDir()},
		"root":    RealSource{Root: t.TempDir()},
		"noexec":  RealSource{NoExec: true},
	} {
		if gitSyncLive(src) {
			t.Errorf("%s source counted as live", name)
		}
		f := map[string]string{}
		collectGitSync(context.Background(), src, Options{GitSync: GitSyncOptions{Checkouts: []string{"/x"}}}, gsNow, f)
		if len(f) != 0 {
			t.Errorf("%s: facts published: %v", name, f)
		}
	}
	if !gitSyncLive(RealSource{}) || !gitSyncLive(RealSource{Root: "/"}) {
		t.Errorf("the live source must be live")
	}
}

// fakeGitBin writes a shell script that stands in for the git binary.
func fakeGitBin(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLsRemoteHangIsBoundedAndKillsTheProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	bin := fakeGitBin(t, "sleep 60 &\necho $! > "+pidFile+"\nwait\n")
	start := time.Now()
	f := lsRemoteMain(realGitRunner(bin), "/x", time.Second, time.Now)
	if f.Verdict != GitFetchHang {
		t.Fatalf("verdict %s, want fetch-auth-hang (%+v)", f.Verdict, f)
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("a 1 s probe took %s", d)
	}
	if f.TimeoutS != 1 || f.ElapsedMS < 900 || f.ElapsedMS > 5000 {
		t.Fatalf("timeout_s=%d elapsed_ms=%d", f.TimeoutS, f.ElapsedMS)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child pid not recorded: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil { // ESRCH once it is reaped or gone
			return
		}
		if b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); strings.Contains(string(b), ") Z ") {
			return // killed, only awaiting reaping by init
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("grandchild %d survived the group kill", pid)
}

func TestGitSyncAgainstRealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git binary")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.invalid")
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	origin := filepath.Join(root, "origin.git")
	git(root, "init", "-q", "--bare", "-b", "main", origin)
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	git(root, "clone", "-q", origin, a)
	git(a, "checkout", "-q", "-b", "main")
	for i := 0; i < 2; i++ {
		if err := os.WriteFile(filepath.Join(a, "f"), []byte(strconv.Itoa(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		git(a, "add", "f")
		git(a, "commit", "-q", "-m", "c"+strconv.Itoa(i))
	}
	git(a, "push", "-q", "origin", "main")
	git(root, "clone", "-q", origin, b)
	// a advances origin by 3 commits; b has not fetched them yet, then fetches.
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(a, "g"), []byte(strconv.Itoa(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		git(a, "add", "g")
		git(a, "commit", "-q", "-m", "d"+strconv.Itoa(i))
	}
	git(a, "push", "-q", "origin", "main")
	headB := git(b, "rev-parse", "HEAD")
	git(b, "fetch", "-q", "origin") // origin/main known locally, HEAD 3 behind
	if err := os.WriteFile(filepath.Join(b, "dirty"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	originMain := git(a, "rev-parse", "HEAD")
	// a third checkout whose origin vanished: ls-remote fails, local rows still read.
	git(root, "clone", "-q", origin, filepath.Join(root, "c"))
	git(filepath.Join(root, "c"), "remote", "set-url", "origin", filepath.Join(root, "gone.git"))

	now := time.Now().UTC()
	f := gsRun(t, GitSyncOptions{
		Checkouts: []string{b, filepath.Join(root, "missing"), filepath.Join(root, "c")},
		Wait:      true, Cache: &GitSyncCache{}, FetchTimeout: 10 * time.Second,
	}, now)
	r := rowOf(t, f, 0)
	if r["state"] != "ok" || r["head"] != headB || r["origin_main"] != originMain || r["behind"] != "3" || r["ahead"] != "0" ||
		r["branch"] != "main" || r["dirty"] != "1" || r["fetch"] != "ok" || r["remote_main"] != originMain {
		t.Fatalf("real git row: %v", r)
	}
	if r["origin_main_age_s"] == "-" {
		t.Errorf("origin_main_age_s unreadable on a repo that fetched: %v", r)
	} else if age, _ := strconv.Atoi(r["origin_main_age_s"]); age < 0 || age > 120 {
		t.Errorf("origin_main_age_s = %s", r["origin_main_age_s"])
	}
	if m := rowOf(t, f, 1); m["state"] != "absent" {
		t.Errorf("missing row: %v", m)
	}
	c := rowOf(t, f, 2)
	if c["state"] != "ok" || c["fetch"] == "ok" || c["fetch"] == "-" {
		t.Errorf("a checkout with a dead origin must show a failing fetch verdict: %v", c)
	}
	// The collector wrote nothing: the clone's refs and index are as they were.
	if got := git(b, "rev-parse", "HEAD"); got != headB {
		t.Errorf("HEAD moved: %s", got)
	}
	if got := git(b, "status", "--porcelain"); got != "?? dirty" {
		t.Errorf("worktree changed: %q", got)
	}
}
