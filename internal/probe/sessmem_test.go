package probe

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fxProc writes one /proc/<pid> entry: stat with ppid, cmdline, and either
// smaps_rollup Pss or status VmRSS (kib < 0 writes neither).
func fxProc(t *testing.T, root string, pid, ppid int, argv []string, pssKiB, rssKiB int64) {
	t.Helper()
	d := filepath.Join(root, "proc", fmt.Sprint(pid))
	stat := fmt.Sprintf("%d (x y) S %d 1 1 0 -1 0 0 0 0 0 5 5 0 0 20 0 1 0 100 0 0", pid, ppid)
	writeFile(t, filepath.Join(d, "stat"), stat, 0o644)
	writeFile(t, filepath.Join(d, "cmdline"), strings.Join(argv, "\x00")+"\x00", 0o644)
	if pssKiB >= 0 {
		writeFile(t, filepath.Join(d, "smaps_rollup"), fmt.Sprintf("Rss: 1 kB\nPss:   %d kB\n", pssKiB), 0o644)
	}
	if rssKiB >= 0 {
		writeFile(t, filepath.Join(d, "status"), fmt.Sprintf("Name: x\nVmRSS:\t %d kB\n", rssKiB), 0o644)
	}
}

func sessOpts() Options {
	uid := os.Getuid()
	return Options{UID: &uid}
}

func TestCollectSessMem(t *testing.T) {
	root := t.TempDir()
	// Claude daemon (argv0 claude, argv1 daemon) parents two sessions:
	// pty-host -> session -> {mcp node, codex under claude}.
	fxProc(t, root, 10, 1, []string{"/home/user/.local/bin/claude", "daemon", "run"}, 50*1024, -1)
	fxProc(t, root, 20, 10, []string{"claude", "bg-pty-host"}, 10*1024, -1)
	fxProc(t, root, 21, 20, []string{"claude", "bg-spare"}, 900*1024, -1)
	fxProc(t, root, 22, 21, []string{"node", "/opt/fleet-example/mcp/server.js"}, 300*1024, -1)
	fxProc(t, root, 23, 21, []string{"codex", "mcp-server"}, 200*1024, -1) // counted in claude's tree
	fxProc(t, root, 30, 10, []string{"claude", "bg-pty-host"}, 10*1024, -1)
	fxProc(t, root, 31, 30, []string{"claude", "bg-spare"}, 400*1024, -1)
	fxProc(t, root, 32, 31, []string{"bash"}, -1, 6*1024) // no smaps: RSS fallback for this pid
	// An idle spare under its own pty-host... a childless root:
	fxProc(t, root, 40, 1, []string{"claude", "bg-spare"}, 300*1024, -1)
	// A codex session (rust binary) with one child, and cline via node.
	fxProc(t, root, 50, 1, []string{"/usr/bin/codex", "-m", "gpt-6-astra"}, 1400*1024, -1)
	fxProc(t, root, 51, 50, []string{"bash", "-c", "x"}, 100*1024, -1)
	fxProc(t, root, 60, 1, []string{"node", "/home/user/.local/bin/cline", "-y"}, 600*1024, -1)
	fxProc(t, root, 61, 60, []string{"git", "status"}, 64*1024, -1)
	// agy-real reads agy.
	fxProc(t, root, 70, 1, []string{"/home/user/.local/bin/agy-real"}, 700*1024, -1)
	fxProc(t, root, 71, 70, []string{"sh"}, 1024, -1)

	// An interactive claude-real (node-2 shape) that started a second daemon with
	// one background session: the session is its own root, not the
	// interactive session's.
	fxProc(t, root, 80, 1, []string{"/h/.local/bin/claude-real", "--settings", "{}"}, 500*1024, -1)
	fxProc(t, root, 81, 80, []string{"/h/.local/bin/claude-real", "daemon", "run"}, 40*1024, -1)
	fxProc(t, root, 82, 81, []string{"claude", "bg-pty-host"}, 10*1024, -1)
	fxProc(t, root, 83, 82, []string{"claude", "bg-spare"}, 290*1024, -1)
	fxProc(t, root, 84, 83, []string{"sh"}, 0, -1)

	facts := map[string]string{}
	now := time.Date(2026, 11, 13, 17, 0, 0, 0, time.UTC)
	collectSessMem(context.Background(), FixtureSource{Dir: root}, sessOpts(), now, facts)
	want := map[string]string{
		"sessmem.state":      "observed",
		"sessmem.basis":      "pss",
		"sessmem.idle":       "1",
		"sessmem.claude.n":   "4",
		"sessmem.claude.mib": "1410,500,416,300", // 10+900+300+200 ; interactive 80 without the daemon below it ; 10+400+6 ; 10+290+0
		"sessmem.codex.n":    "1",
		"sessmem.codex.mib":  "1500",
		"sessmem.cline.n":    "1",
		"sessmem.cline.mib":  "664",
		"sessmem.agy.n":      "1",
		"sessmem.agy.mib":    "701",
		"sessmem.checked_at": "2026-11-13T17:00:00Z",
	}
	if len(facts) != len(want) {
		t.Errorf("facts = %v", facts)
	}
	for k, v := range want {
		if facts[k] != v {
			t.Errorf("%s = %q, want %q", k, facts[k], v)
		}
	}
}

func TestCollectSessMemRSSBasisAndOtherUID(t *testing.T) {
	root := t.TempDir()
	fxProc(t, root, 50, 1, []string{"codex"}, -1, 2048*1024)
	fxProc(t, root, 51, 50, []string{"sh"}, -1, 1024)
	facts := map[string]string{}
	collectSessMem(context.Background(), FixtureSource{Dir: root}, sessOpts(), time.Now(), facts)
	if facts["sessmem.basis"] != "rss" || facts["sessmem.codex.mib"] != "2049" {
		t.Fatalf("rss fallback: %v", facts)
	}
	other := os.Getuid() + 1
	facts = map[string]string{}
	collectSessMem(context.Background(), FixtureSource{Dir: root}, Options{UID: &other}, time.Now(), facts)
	if facts["sessmem.state"] != "observed" || facts["sessmem.codex.n"] != "" {
		t.Fatalf("another uid's processes counted: %v", facts)
	}
}

func TestCollectSessMemCapAndErrors(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < SessMemMaxList+3; i++ {
		fxProc(t, root, 1000+2*i, 1, []string{"claude"}, int64(i+1)*1024, -1)
		fxProc(t, root, 1001+2*i, 1000+2*i, []string{"sh"}, 0, -1)
	}
	facts := map[string]string{}
	collectSessMem(context.Background(), FixtureSource{Dir: root}, sessOpts(), time.Now(), facts)
	if facts["sessmem.claude.n"] != fmt.Sprint(SessMemMaxList+3) {
		t.Errorf("n = %q", facts["sessmem.claude.n"])
	}
	list := strings.Split(facts["sessmem.claude.mib"], ",")
	if len(list) != SessMemMaxList || list[0] != fmt.Sprint(SessMemMaxList+3) {
		t.Errorf("list capped wrong: len=%d first=%s", len(list), list[0])
	}
	facts = map[string]string{}
	collectSessMem(context.Background(), FixtureSource{Dir: t.TempDir()}, sessOpts(), time.Now(), facts)
	if facts["sessmem.state"] != "error" || facts["sessmem.reason"] != "no_proc" {
		t.Errorf("empty /proc: %v", facts)
	}
	facts = map[string]string{}
	collectSessMem(context.Background(), toolNoStatSource{FixtureSource{Dir: root}}, sessOpts(), time.Now(), facts)
	if facts["sessmem.reason"] != "uid_unreadable" {
		t.Errorf("no stat: %v", facts)
	}
}

func TestSessToolOf(t *testing.T) {
	cases := map[string]struct {
		tool   string
		daemon bool
	}{
		"claude\x00bg-spare":                   {"claude", false},
		"/x/claude\x00daemon\x00run":           {"claude", true},
		"node\x00/x/cline\x00-y":               {"cline", false},
		"bun\x00/x/claude\x00daemon":           {"claude", true},
		"node\x00/x/server.js":                 {"", false},
		"agy-real\x00--print":                  {"agy", false},
		"/h/.local/bin/codex-real\x00--config": {"codex", false},
		"/h/.local/bin/claude-real\x00daemon":  {"claude", true},
		"realx\x00":                            {"", false},
		"codex exec -m gpt-6-astra":            {"codex", false}, // rewritten title: first word
		"":                                     {"", false},
		"node":                                 {"", false},
		"/usr/lib/claude-code/claude\x00-p":    {"claude", false},
	}
	for in, want := range cases {
		tool, d := sessToolOf([]byte(in + "\x00"))
		if tool != want.tool || d != want.daemon {
			t.Errorf("%q: got %q/%v want %q/%v", in, tool, d, want.tool, want.daemon)
		}
	}
}

// TestCollectPublishesSessMem pins the wiring into Collect: an empty fixture
// host has no /proc, so the reading is an error, not absent.
func TestCollectPublishesSessMem(t *testing.T) {
	r := Collect(context.Background(), FixtureSource{Dir: t.TempDir()}, Options{Now: fixedNow, Hostname: "empty"})
	if r.Facts["sessmem.state"] != "error" || r.Facts["sessmem.reason"] != "no_proc" {
		t.Fatalf("sessmem facts missing from Collect: %v", r.Facts)
	}
}
