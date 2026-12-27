package place

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReceiptProvenanceRequired: a PASS receipt with a valid digest that
// lacks provenance, or carries repo_head UNKNOWN or malformed fields, does not
// admit a host; the S6 waiver path is held to the same rule; a receipt that
// already fails an earlier check keeps its earlier reason.
func TestReceiptProvenanceRequired(t *testing.T) {
	now := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour)
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string // "" = admitted
	}{
		{"complete", func(map[string]any) {}, ""},
		{"no repo_head", func(o map[string]any) { delete(o, "repo_head") }, "receipt provenance: repo_head missing or not a 40-hex commit"},
		{"repo_head UNKNOWN", func(o map[string]any) { o["repo_head"] = "UNKNOWN" }, "receipt provenance: repo_head UNKNOWN"},
		{"short repo_head", func(o map[string]any) { o["repo_head"] = "0123456" }, "receipt provenance: repo_head missing or not a 40-hex commit"},
		{"uppercase repo_head", func(o map[string]any) { o["repo_head"] = strings.ToUpper(testHead) }, "receipt provenance: repo_head missing or not a 40-hex commit"},
		{"no probe_sha256", func(o map[string]any) { delete(o, "probe_sha256") }, "receipt provenance: probe_sha256 missing or not 64 hex"},
		{"probe_sha256 not a string", func(o map[string]any) { o["probe_sha256"] = 7 }, "receipt provenance: probe_sha256 missing or not 64 hex"},
		{"no magicdns", func(o map[string]any) { delete(o, "magicdns") }, "receipt provenance: magicdns missing or not a host name"},
		{"magicdns with a space", func(o map[string]any) { o["magicdns"] = "node-3 .example.invalid" }, "receipt provenance: magicdns missing or not a host name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := passObj("node-3", at)
			tc.mutate(o)
			dir := t.TempDir()
			writeReceipt(t, dir, "node-3", signed(t, o))
			rc := ReadReceipt(dir, "node-3", now)
			if tc.want == "" {
				if !rc.OK {
					t.Fatalf("complete receipt refused: %q", rc.Reason)
				}
				return
			}
			if rc.OK || rc.Reason != tc.want {
				t.Fatalf("OK=%v reason %q, want refused %q", rc.OK, rc.Reason, tc.want)
			}
		})
	}

	// The S6 waiver admits nothing without provenance either.
	o := mismatchObj("node-2", t0.Add(-time.Hour), bootIDs...)
	delete(o, "repo_head")
	if rc := readWith(t, o, s6on); rc.OK || !strings.HasPrefix(rc.Reason, "receipt provenance:") {
		t.Fatalf("waived receipt without provenance: OK=%v %q", rc.OK, rc.Reason)
	}
	// An earlier failure keeps its reason: a MISMATCH without provenance reads
	// as a MISMATCH, not as a provenance failure.
	o = mismatchObj("node-2", t0.Add(-time.Hour), "S1.subvol.data")
	delete(o, "repo_head")
	if rc := readWith(t, o, ReceiptPolicy{}); rc.OK || rc.Reason != "receipt verdict MISMATCH exit 1" {
		t.Fatalf("mismatch without provenance: %q", rc.Reason)
	}
}

// TestReceiptHeadKnown: with HeadKnown set, an otherwise admissible receipt
// is admitted only when its repo_head is landed; "not landed" and a checker
// error both refuse, with the head named.
func TestReceiptHeadKnown(t *testing.T) {
	now := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	writeReceipt(t, dir, "node-3", signed(t, passObj("node-3", now.Add(-time.Hour))))
	var asked []string
	for _, tc := range []struct {
		name string
		fn   func(string) (bool, error)
		want string
	}{
		{"landed", func(h string) (bool, error) { asked = append(asked, h); return true, nil }, ""},
		{"not landed", func(string) (bool, error) { return false, nil }, "receipt provenance: repo_head 0123456789ab is not a landed fleet-host commit"},
		{"checker error", func(string) (bool, error) { return false, errors.New("boom") }, "receipt provenance: repo_head 0123456789ab could not be checked: boom"},
	} {
		rc := ReadReceiptPolicy(dir, "node-3", now, ReceiptPolicy{HeadKnown: tc.fn})
		if (tc.want == "") != rc.OK || (tc.want != "" && rc.Reason != tc.want) {
			t.Errorf("%s: OK=%v reason %q, want %q", tc.name, rc.OK, rc.Reason, tc.want)
		}
	}
	if len(asked) != 1 || asked[0] != testHead {
		t.Errorf("HeadKnown asked %v, want [%s]", asked, testHead)
	}
	// A receipt refused earlier never reaches the checker.
	stale := t.TempDir()
	writeReceipt(t, stale, "node-3", signed(t, passObj("node-3", now.Add(-30*24*time.Hour))))
	called := false
	ReadReceiptPolicy(stale, "node-3", now, ReceiptPolicy{HeadKnown: func(string) (bool, error) { called = true; return true, nil }})
	if called {
		t.Error("HeadKnown ran for a stale receipt")
	}
}

// TestGitHeadKnownCache: yes is cached for good, no for a minute, an error
// never; exit codes other than 0/1 are errors.
func TestGitHeadKnownCache(t *testing.T) {
	clock := t0
	rc, calls := 0, 0
	var runErr error
	run := func(ctx context.Context, repo, head, ref string) (int, error) {
		calls++
		if repo != "/r" || ref != "origin/main" {
			t.Fatalf("run(%q, %q, %q)", repo, head, ref)
		}
		return rc, runErr
	}
	known := GitHeadKnown("/r", "origin/main", run, func() time.Time { return clock })

	rc = 1
	if ok, err := known("h1"); ok || err != nil {
		t.Fatalf("not ancestor: %v %v", ok, err)
	}
	rc = 0
	if ok, _ := known("h1"); ok || calls != 1 {
		t.Fatalf("negative not cached: ok=%v calls=%d", ok, calls)
	}
	clock = clock.Add(headNegativeTTL + time.Second)
	if ok, _ := known("h1"); !ok || calls != 2 {
		t.Fatalf("negative did not expire: ok=%v calls=%d", ok, calls)
	}
	rc = 1
	if ok, _ := known("h1"); !ok || calls != 2 {
		t.Fatalf("positive not cached: ok=%v calls=%d", ok, calls)
	}
	rc = 128
	if ok, err := known("h2"); ok || err == nil {
		t.Fatalf("exit 128: %v %v, want error", ok, err)
	}
	rc, runErr = 0, errors.New("no git")
	if ok, err := known("h2"); ok || err == nil || calls != 4 {
		t.Fatalf("runner error: %v %v calls=%d (errors are not cached)", ok, err, calls)
	}
}

// TestGitHeadKnownRealGit runs the real runner against a throwaway repo: a
// commit on origin/main is landed, a commit only on a side branch is not, and
// a hash the repo has never seen is an error.
func TestGitHeadKnownRealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "f")
	git("commit", "-q", "-m", "one")
	landed := git("rev-parse", "HEAD")
	git("update-ref", "refs/remotes/origin/main", landed)
	git("checkout", "-q", "-b", "side")
	git("commit", "-q", "--allow-empty", "-m", "side")
	side := git("rev-parse", "HEAD")

	known := GitHeadKnown(dir, "origin/main", ExecHeadRunner, time.Now)
	if ok, err := known(landed); !ok || err != nil {
		t.Errorf("landed: %v %v", ok, err)
	}
	if ok, err := known(side); ok || err != nil {
		t.Errorf("side branch: %v %v, want not landed", ok, err)
	}
	if ok, err := known(strings.Repeat("e", 40)); ok || err == nil {
		t.Errorf("unknown object: %v %v, want error", ok, err)
	}
}
