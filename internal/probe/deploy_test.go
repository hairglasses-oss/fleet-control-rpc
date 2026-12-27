package probe

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	shaA = "6789abcdef0123456789abcdef0123456789abcd"
	shaB = "1111111111111111111111111111111111111111"
	// 2026-11-10 11:39:33 -0800
	commitUnix = "1794339573"
	// the same instant, RFC 3339 UTC
	commitRFC = "2026-11-10T19:39:33Z"
	// A dir the fixture maps under the temp root; never a real path.
	fxDir = "/home/dev/deploy/scripts"
)

const timerActive = "LoadState=loaded\nActiveState=active\nLastTriggerUSec=Tue 2026-11-10 19:48:07 UTC\n"

func fxRoot(t *testing.T) string { t.Helper(); return t.TempDir() }

func fxWrite(t *testing.T, root, rel, body string) {
	t.Helper()
	mustWrite(t, filepath.Join(root, rel), body)
}

func deployFacts(t *testing.T, root string) map[string]string {
	t.Helper()
	f := map[string]string{}
	collectDeploy(context.Background(), FixtureSource{Dir: root}, Options{DeployScriptsDir: fxDir}, f)
	return f
}

func wantFacts(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected fact %s=%q", k, got[k])
		}
	}
}

func gitOK(root string) func(*testing.T) {
	return func(t *testing.T) {
		fxWrite(t, root, "cmd/git._C.out", commitUnix+"\n")
		fxWrite(t, root, "cmd/systemctl.__user.out", timerActive)
	}
}

func TestDeploySymbolicRefLoose(t *testing.T) {
	root := fxRoot(t)
	gitOK(root)(t)
	fxWrite(t, root, fxDir+"/.git/HEAD", "ref: refs/heads/deploy\n")
	fxWrite(t, root, fxDir+"/.git/refs/heads/deploy", shaA+"\n")
	wantFacts(t, deployFacts(t, root), map[string]string{
		"deploy.scripts_state": "observed", "deploy.scripts_sha": shaA, "deploy.scripts_committed_at": commitRFC,
		"deploy.timer_active": "active", "deploy.timer_last_trigger": "2026-11-10T19:48:07Z",
	})
}

func TestDeployPackedRefs(t *testing.T) {
	root := fxRoot(t)
	gitOK(root)(t)
	fxWrite(t, root, fxDir+"/.git/HEAD", "ref: refs/heads/deploy\n")
	fxWrite(t, root, fxDir+"/.git/packed-refs", "# pack-refs with: peeled fully-peeled sorted\n"+
		shaB+" refs/heads/main\n"+shaA+" refs/heads/deploy\n^"+shaB+"\n")
	f := deployFacts(t, root)
	if f["deploy.scripts_state"] != "observed" || f["deploy.scripts_sha"] != shaA {
		t.Fatalf("packed ref: %v", f)
	}
	// A loose ref wins over the packed one.
	fxWrite(t, root, fxDir+"/.git/refs/heads/deploy", shaB+"\n")
	if f := deployFacts(t, root); f["deploy.scripts_sha"] != shaB {
		t.Fatalf("loose must win: %v", f)
	}
}

func TestDeployDetachedHead(t *testing.T) {
	root := fxRoot(t)
	gitOK(root)(t)
	fxWrite(t, root, fxDir+"/.git/HEAD", shaA+"\n")
	if f := deployFacts(t, root); f["deploy.scripts_state"] != "observed" || f["deploy.scripts_sha"] != shaA {
		t.Fatalf("detached: %v", f)
	}
}

// A .git file points at a worktree gitdir; HEAD lives there, the branch in the
// common dir (relative commondir), and packed-refs likewise.
func TestDeployGitFileWorktree(t *testing.T) {
	root := fxRoot(t)
	gitOK(root)(t)
	fxWrite(t, root, fxDir+"/.git", "gitdir: /home/dev/repo/.git/worktrees/deploy\n")
	fxWrite(t, root, "/home/dev/repo/.git/worktrees/deploy/HEAD", "ref: refs/heads/deploy\n")
	fxWrite(t, root, "/home/dev/repo/.git/worktrees/deploy/commondir", "../..\n")
	fxWrite(t, root, "/home/dev/repo/.git/packed-refs", shaA+" refs/heads/deploy\n")
	if f := deployFacts(t, root); f["deploy.scripts_state"] != "observed" || f["deploy.scripts_sha"] != shaA {
		t.Fatalf("worktree packed: %v", f)
	}
	fxWrite(t, root, "/home/dev/repo/.git/refs/heads/deploy", shaB+"\n")
	if f := deployFacts(t, root); f["deploy.scripts_sha"] != shaB {
		t.Fatalf("worktree loose: %v", f)
	}
	// A relative gitdir resolves against the checkout.
	root2 := fxRoot(t)
	gitOK(root2)(t)
	fxWrite(t, root2, fxDir+"/.git", "gitdir: ../gd\n")
	fxWrite(t, root2, "/home/dev/deploy/gd/HEAD", shaB+"\n")
	if f := deployFacts(t, root2); f["deploy.scripts_sha"] != shaB {
		t.Fatalf("relative gitdir: %v", f)
	}
}

func TestDeployAbsentStillReportsTimer(t *testing.T) {
	root := fxRoot(t)
	fxWrite(t, root, "cmd/systemctl.__user.out", "LoadState=not-found\nActiveState=inactive\nLastTriggerUSec=\n")
	wantFacts(t, deployFacts(t, root), map[string]string{
		"deploy.scripts_state": "absent", "deploy.scripts_reason": "no_checkout", "deploy.timer_active": "absent",
	})
	// A directory with no .git is also not a checkout.
	if err := os.MkdirAll(filepath.Join(root, fxDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if f := deployFacts(t, root); f["deploy.scripts_state"] != "absent" {
		t.Fatalf("no .git: %v", f)
	}
}

func TestDeployErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		head, reason string
		extra        map[string]string
	}{
		"garbage head":        {"hello\n", "bad_head", nil},
		"ref traversal":       {"ref: refs/../../etc/passwd\n", "bad_ref", nil},
		"ref outside refs":    {"ref: HEAD\n", "bad_ref", nil},
		"unresolved":          {"ref: refs/heads/gone\n", "ref_unresolved", nil},
		"loose ref not a sha": {"ref: refs/heads/x\n", "ref_unresolved", map[string]string{"/.git/refs/heads/x": "not-a-sha\n"}},
		"short sha":           {"8756413\n", "bad_head", nil},
	} {
		t.Run(name, func(t *testing.T) {
			root := fxRoot(t)
			gitOK(root)(t)
			fxWrite(t, root, fxDir+"/.git/HEAD", tc.head)
			for p, b := range tc.extra {
				fxWrite(t, root, fxDir+p, b)
			}
			f := deployFacts(t, root)
			if f["deploy.scripts_state"] != "error" || f["deploy.scripts_reason"] != tc.reason || f["deploy.scripts_sha"] != "" {
				t.Fatalf("%s: %v", name, f)
			}
		})
	}
	// .git present but no HEAD.
	root := fxRoot(t)
	fxWrite(t, root, fxDir+"/.git/config", "x")
	if f := deployFacts(t, root); f["deploy.scripts_state"] != "error" || f["deploy.scripts_reason"] != "no_head" {
		t.Fatalf("no head: %v", f)
	}
	// A .git file that is not a gitdir pointer.
	root = fxRoot(t)
	fxWrite(t, root, fxDir+"/.git", "something else\n")
	if f := deployFacts(t, root); f["deploy.scripts_reason"] != "git_unreadable" {
		t.Fatalf("bad .git file: %v", f)
	}
}

func TestDeployCommitTimeOptional(t *testing.T) {
	root := fxRoot(t)
	fxWrite(t, root, fxDir+"/.git/HEAD", shaA+"\n")
	fxWrite(t, root, "cmd/systemctl.__user.out", timerActive)
	// No git fixture at all: the sha is still reported, the time is left out.
	f := deployFacts(t, root)
	if f["deploy.scripts_state"] != "observed" || f["deploy.scripts_sha"] != shaA {
		t.Fatalf("%v", f)
	}
	if v, ok := f["deploy.scripts_committed_at"]; ok {
		t.Fatalf("committed_at without git: %q", v)
	}
	for _, bad := range []string{"", "garbage", "0", "-5"} {
		fxWrite(t, root, "cmd/git._C.out", bad)
		if _, ok := deployFacts(t, root)["deploy.scripts_committed_at"]; ok {
			t.Fatalf("committed_at from %q", bad)
		}
	}
}

func TestDeployTimerStates(t *testing.T) {
	for name, tc := range map[string]struct {
		out, active, last string
		fail              bool
	}{
		"active":       {timerActive, "active", "2026-11-10T19:48:07Z", false},
		"inactive":     {"LoadState=loaded\nActiveState=inactive\nLastTriggerUSec=n/a\n", "inactive", "", false},
		"failed":       {"LoadState=loaded\nActiveState=failed\nLastTriggerUSec=\n", "inactive", "", false},
		"absent":       {"LoadState=not-found\nActiveState=inactive\nLastTriggerUSec=\n", "absent", "", false},
		"odd state":    {"LoadState=loaded\nActiveState=wibble\n", "unknown", "", false},
		"local zone":   {"LoadState=loaded\nActiveState=active\nLastTriggerUSec=Tue 2026-11-10 11:48:07 PST\n", "active", "", false},
		"no systemctl": {"", "unknown", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			root := fxRoot(t)
			fxWrite(t, root, fxDir+"/.git/HEAD", shaA+"\n")
			if tc.fail {
				fxWrite(t, root, "cmd/systemctl.__user.err", "")
			} else {
				fxWrite(t, root, "cmd/systemctl.__user.out", tc.out)
			}
			f := deployFacts(t, root)
			if f["deploy.timer_active"] != tc.active || f["deploy.timer_last_trigger"] != tc.last {
				t.Fatalf("%s: %v", name, f)
			}
		})
	}
}

// recSource records every command so the test can assert what ran and with
// what deadline.
type recSource struct {
	FixtureSource
	runs     [][]string
	deadline map[string]time.Duration
}

func (r *recSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.runs = append(r.runs, append([]string{name}, args...))
	if dl, ok := ctx.Deadline(); ok {
		if r.deadline == nil {
			r.deadline = map[string]time.Duration{}
		}
		r.deadline[name] = time.Until(dl)
	}
	return r.FixtureSource.Run(ctx, name, args...)
}

func TestDeployCommandsBoundedAndNoLeak(t *testing.T) {
	root := fxRoot(t)
	gitOK(root)(t)
	fxWrite(t, root, fxDir+"/.git/HEAD", "ref: refs/heads/deploy\n")
	fxWrite(t, root, fxDir+"/.git/refs/heads/deploy", shaA+"\n")
	src := &recSource{FixtureSource: FixtureSource{Dir: root}}
	f := map[string]string{}
	collectDeploy(context.Background(), src, Options{DeployScriptsDir: fxDir + "/"}, f)
	if len(src.runs) != 2 {
		t.Fatalf("runs: %v", src.runs)
	}
	if got := strings.Join(src.runs[0], " "); got != "git -C "+fxDir+" log -1 --format=%ct "+shaA {
		t.Fatalf("git argv: %q", got)
	}
	if got := strings.Join(src.runs[1], " "); got != "systemctl --user show --timestamp=utc -p LoadState,ActiveState,LastTriggerUSec hg-deploy-checkout.timer" {
		t.Fatalf("systemctl argv: %q", got)
	}
	for n, d := range src.deadline {
		if d <= 0 || d > 2*time.Second {
			t.Errorf("%s deadline %v, want within 2s", n, d)
		}
	}
	for k, v := range f {
		if strings.Contains(v, "/home") || strings.Contains(v, "fx") {
			t.Errorf("fact %s leaks a path: %q", k, v)
		}
	}
}

// Off by default: no directory configured means no deploy.* fact and no
// effect on labels or Errors; a relative directory is an error, not a read.
func TestDeployOffAndRelative(t *testing.T) {
	root := fxRoot(t)
	f := map[string]string{}
	collectDeploy(context.Background(), FixtureSource{Dir: root}, Options{}, f)
	if len(f) != 0 {
		t.Fatalf("off: %v", f)
	}
	collectDeploy(context.Background(), FixtureSource{Dir: root}, Options{DeployScriptsDir: "relative/dir"}, f)
	if f["deploy.scripts_state"] != "error" || f["deploy.scripts_reason"] != "no_checkout" {
		t.Fatalf("relative: %v", f)
	}
	rep := Collect(context.Background(), FixtureSource{Dir: root}, Options{DeployScriptsDir: fxDir, Hostname: "fx", Now: func() time.Time { return time.Unix(1, 0) }})
	if rep.Facts["deploy.scripts_state"] != "absent" {
		t.Fatalf("Collect: %v", rep.Facts)
	}
	for _, e := range rep.Errors {
		if strings.Contains(e, "deploy") {
			t.Errorf("deploy added to Errors: %q", e)
		}
	}
	rep = Collect(context.Background(), FixtureSource{Dir: root}, Options{Hostname: "fx"})
	for k := range rep.Facts {
		if strings.HasPrefix(k, "deploy.") {
			t.Errorf("deploy fact %s with the collector off", k)
		}
	}
}

func TestDefaultDeployScriptsDir(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := DefaultDeployScriptsDir(env(map[string]string{"HOME": "/srv/user"})); got != "/srv/user/.local/share/fleet/deploy/scripts" {
		t.Fatal(got)
	}
	if got := DefaultDeployScriptsDir(env(map[string]string{"HOME": "/srv/user", "FLEET_DEPLOY_SCRIPTS_DIR": "/x/y"})); got != "/x/y" {
		t.Fatal(got)
	}
	if got := DefaultDeployScriptsDir(env(nil)); got != "" {
		t.Fatal(got)
	}
}

// Real git, real files: the reader agrees with `git rev-parse HEAD` for a
// symbolic ref, after pack-refs, and for a linked worktree.
func TestDeployAgainstRealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_DATE=2026-11-10T11:39:33-0800", "GIT_COMMITTER_DATE=2026-11-10T11:39:33-0800")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(repo, "init", "-q", "-b", "deploy")
	git(repo, "commit", "-q", "--allow-empty", "-m", "one")
	check := func(dir string) {
		t.Helper()
		f := map[string]string{}
		collectDeploy(context.Background(), RealSource{Timeout: 5 * time.Second}, Options{DeployScriptsDir: dir}, f)
		if f["deploy.scripts_state"] != "observed" || f["deploy.scripts_sha"] != git(dir, "rev-parse", "HEAD") {
			t.Fatalf("%s: %v", dir, f)
		}
		if f["deploy.scripts_committed_at"] != commitRFC {
			t.Fatalf("committed_at %q, want %s", f["deploy.scripts_committed_at"], commitRFC)
		}
	}
	check(repo)
	git(repo, "pack-refs", "--all")
	check(repo)
	wt := filepath.Join(t.TempDir(), "wt")
	git(repo, "worktree", "add", "-q", "-b", "other", wt)
	check(wt)
}
