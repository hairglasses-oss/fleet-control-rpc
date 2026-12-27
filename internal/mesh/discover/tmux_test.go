package discover

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// faketmux answers `-S <sock> list-panes -a -F ...` from the socket's basename.
const fakeTmux = `#!/bin/sh
# $1=-S $2=socket $3=list-panes ...
case "$(basename "$2")" in
  default) printf '100 main:0.0\n101 other:1.2\n' ;;
  agent-x) printf '200 agent-x:0.0\n' ;;
  dead) exit 1 ;;
  *) exit 1 ;;
esac
`

func TestTmuxSocketsAndPaneTableAcrossServers(t *testing.T) {
	dir := t.TempDir()
	sockDir := filepath.Join(dir, "tmux-1000")
	if err := os.Mkdir(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"default", "agent-x", "dead"} {
		l, err := net.Listen("unix", filepath.Join(sockDir, n))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
	}
	if err := os.WriteFile(filepath.Join(sockDir, "notasocket"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	socks := TmuxSockets([]string{sockDir, filepath.Join(dir, "missing")})
	if len(socks) != 3 || filepath.Base(socks[0]) != "default" {
		t.Fatalf("sockets %v", socks)
	}
	bin := filepath.Join(dir, "tmux")
	if err := os.WriteFile(bin, []byte(fakeTmux), 0o755); err != nil {
		t.Fatal(err)
	}
	m, problem := paneTable(context.Background(), Options{TmuxBin: bin, TmuxSockets: socks})
	if problem != "" {
		t.Fatalf("problem: %s", problem)
	}
	want := map[int]string{100: "main:0.0", 101: "other:1.2", 200: "agent-x@agent-x:0.0"}
	if len(m) != len(want) {
		t.Fatalf("panes %v", m)
	}
	for pid, tgt := range want {
		if m[pid] != tgt {
			t.Errorf("pid %d: %q want %q", pid, m[pid], tgt)
		}
	}
	// only dead servers: UNKNOWN, not empty-and-fine
	_, problem = paneTable(context.Background(), Options{TmuxBin: bin, TmuxSockets: []string{filepath.Join(sockDir, "dead")}})
	if problem == "" {
		t.Fatal("no live server must be reported")
	}
}

func TestSplitTmuxTarget(t *testing.T) {
	cases := map[string][2]string{
		"main:0.0":                  {"", "main:0.0"},
		"agent-x@agent-x:0.0":       {"agent-x", "agent-x:0.0"},
		"NODE-2_codex_hg_16:1.1":    {"", "NODE-2_codex_hg_16:1.1"},
		"sess@name:2.3":             {"sess", "name:2.3"},
		"weird:@30.%31":             {"", "weird:@30.%31"}, // registry-style target: '@' after ':' is not a socket
		"job-proof-c@job-proof:0.0": {"job-proof-c", "job-proof:0.0"},
	}
	for in, want := range cases {
		s, tg := SplitTmuxTarget(in)
		if s != want[0] || tg != want[1] {
			t.Errorf("%q: (%q,%q) want (%q,%q)", in, s, tg, want[0], want[1])
		}
	}
}

func TestPaneTableReturnsWhenDetachedChildHoldsStdoutPipe(t *testing.T) {
	if os.Getenv("FLEET_TEST_SETSID_HOLD") == "1" {
		_, _ = syscall.Setsid()
		time.Sleep(1500 * time.Millisecond)
		os.Exit(0)
	}
	origTimeout, origWait := paneTimeout, paneWaitDelay
	paneTimeout = 750 * time.Millisecond
	paneWaitDelay = 150 * time.Millisecond
	defer func() {
		paneTimeout = origTimeout
		paneWaitDelay = origWait
	}()
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sockDir := filepath.Join(dir, "tmux-1000")
	if err := os.Mkdir(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"default", "hung"} {
		l, err := net.Listen("unix", filepath.Join(sockDir, n))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
	}
	script := fmt.Sprintf("#!/bin/sh\ncase \"${2##*/}\" in\n  default) printf '300 ok:0.0\\n' ;;\n  hung)\n    FLEET_TEST_SETSID_HOLD=1 %q -test.run=^TestPaneTableReturnsWhenDetachedChildHoldsStdoutPipe$ &\n    sleep 2\n    ;;\n  *) exit 1 ;;\nesac\n", testExe)
	bin := filepath.Join(dir, "tmux")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	m, problem := paneTable(context.Background(), Options{TmuxBin: bin, TmuxSockets: TmuxSockets([]string{sockDir})})
	elapsed := time.Since(start)
	if elapsed < 800*time.Millisecond || elapsed > 2500*time.Millisecond {
		t.Fatalf("expected WaitDelay bound (~900ms), got %v", elapsed)
	}
	if problem != "" {
		t.Fatalf("unexpected problem: %s", problem)
	}
	if m[300] != "ok:0.0" {
		t.Fatalf("healthy server panes lost: %v", m)
	}
}

func TestZeroAndDeadTmuxSockets(t *testing.T) {
	dir := t.TempDir()
	emptySockDir := filepath.Join(dir, "e")
	if err := os.Mkdir(emptySockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	panes, problem := paneTable(context.Background(), Options{TmuxSocketDirs: []string{emptySockDir}})
	if panes != nil || problem != "" {
		t.Fatalf("zero sockets: panes=%v problem=%q, want nil and empty", panes, problem)
	}

	deadDir := filepath.Join(dir, "d")
	if err := os.Mkdir(deadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(deadDir, "dead"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	bin := filepath.Join(dir, "tmux")
	if err := os.WriteFile(bin, []byte(fakeTmux), 0o755); err != nil {
		t.Fatal(err)
	}

	fpIdle := newFakeProc(t)
	reg := t.TempDir()
	repIdle, _ := Run(context.Background(), Options{
		Host:           "owner-wsl-1",
		RegistryDir:    reg,
		ProcRoot:       fpIdle.root,
		TmuxBin:        bin,
		TmuxSocketDirs: []string{deadDir},
	})
	if len(repIdle.Errors) != 0 {
		t.Fatalf("dead socket with zero sessions needing qualification emitted errors: %v", repIdle.Errors)
	}

	fpCodex := newFakeProc(t)
	fpCodex.add(601, 1, "codex", "9", "", "codex")
	repBusy, _ := Run(context.Background(), Options{
		Host:           "owner-wsl-1",
		RegistryDir:    reg,
		ProcRoot:       fpCodex.root,
		TmuxBin:        bin,
		TmuxSocketDirs: []string{deadDir},
	})
	if len(repBusy.Errors) != 1 {
		t.Fatalf("dead socket with live codex session must emit tmux error, got: %v", repBusy.Errors)
	}
}

func TestParsePaneTableSkipsDeadRemainOnExitPanes(t *testing.T) {
	if paneFormat != "#{?pane_dead,DEAD,#{pane_pid}} #{session_name}:#{window_index}.#{pane_index}" {
		t.Fatalf("unexpected paneFormat: %q", paneFormat)
	}
	panes, bad := ParsePaneTable("100 main:0.0\nDEAD restricted-org-node-1-claude-58ee8990:1.1\n101 other:1.2\n")
	if bad != 0 {
		t.Fatalf("dead pane line caused bad=%d, want 0", bad)
	}
	if len(panes) != 2 || panes[100] != "main:0.0" || panes[101] != "other:1.2" {
		t.Fatalf("unexpected panes: %v", panes)
	}
	for _, bogus := range []string{
		" restricted-org-node-1-claude-58ee8990:1.1\n",
		"DEAD\n",
		"DEAD extra field\n",
	} {
		_, bad = ParsePaneTable(bogus)
		if bad != 1 {
			t.Fatalf("%q: got bad=%d, want 1", bogus, bad)
		}
	}

	dir := t.TempDir()
	sockDir := filepath.Join(dir, "tmux-1000")
	if err := os.Mkdir(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(sockDir, "default"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	script := "#!/bin/sh\nif [ \"$6\" != '#{?pane_dead,DEAD,#{pane_pid}} #{session_name}:#{window_index}.#{pane_index}' ]; then\n  exit 2\nfi\nprintf 'DEAD restricted-org-node-1-claude-58ee8990:1.1\\n100 main:0.0\\n'\n"
	bin := filepath.Join(dir, "tmux")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	m, problem := paneTable(context.Background(), Options{TmuxBin: bin, TmuxSockets: TmuxSockets([]string{sockDir})})
	if problem != "" {
		t.Fatalf("dead pane caused problem: %s", problem)
	}
	if len(m) != 1 || m[100] != "main:0.0" {
		t.Fatalf("unexpected panes from paneTable: %v", m)
	}

	fp := newFakeProc(t)
	fp.add(100, 1, "zsh", "1", "")
	fp.add(101, 100, "codex", "2", "/w/codex", "codex")
	reg := t.TempDir()
	rep, _ := Run(context.Background(), Options{
		Host:           "node-2",
		RegistryDir:    reg,
		ProcRoot:       fp.root,
		TmuxBin:        bin,
		TmuxSocketDirs: []string{sockDir},
	})
	if len(rep.Errors) != 0 {
		t.Fatalf("Run reported errors on dead pane: %v", rep.Errors)
	}
	if len(rep.Sessions) != 1 || rep.Sessions[0].Tmux != "main:0.0" {
		t.Fatalf("unexpected sessions: %+v", rep.Sessions)
	}
}

func TestParsePaneTableSpacesCRLFAndNegativeControls(t *testing.T) {
	table := strings.Join([]string{
		"100 main:0.0\r",
		"DEAD dead session with spaces:1.1\r",
		"101 live session with spaces:2.3\r",
		"102   multi  space  session:0.4  \r",
		"103 sess:with:colon:1.0",
		"   \r",
		"",
		"DEAD restricted-org-node-1-claude-58ee8990:1.1",
	}, "\n")
	panes, bad := ParsePaneTable(table)
	if bad != 0 {
		t.Fatalf("got bad=%d, want 0; panes=%v", bad, panes)
	}
	want := map[int]string{
		100: "main:0.0",
		101: "live session with spaces:2.3",
		102: "multi  space  session:0.4",
		103: "sess:with:colon:1.0",
	}
	if len(panes) != len(want) {
		t.Fatalf("panes len=%d, want %d: %v", len(panes), len(want), panes)
	}
	for pid, target := range want {
		if panes[pid] != target {
			t.Errorf("pid %d = %q, want %q", pid, panes[pid], target)
		}
	}

	bogusCases := []string{
		" restricted-org-node-1-claude-58ee8990:1.1",
		" 100 main:0.0",
		"DEAD",
		"DEAD   ",
		"DEAD extra field",
		"DEAD :0.0",
		"DEAD extra:0.0 field",
		"100",
		"100   ",
		"100 :0.0",
		"100 missing-window-pane",
		"100 session:a.0",
		"100 session:0.b",
		"100 session:.0",
		"100 session:0.",
		"0 main:0.0",
		"-7 main:0.0",
		"abc main:0.0",
		"501x bogus",
	}
	for _, bogus := range bogusCases {
		gotPanes, gotBad := ParsePaneTable(bogus + "\n")
		if gotBad != 1 || len(gotPanes) != 0 {
			t.Fatalf("%q: got panes=%v bad=%d, want empty panes and bad=1", bogus, gotPanes, gotBad)
		}
	}

	mixed := strings.Join([]string{
		"200 valid spaced name:0.1",
		"DEAD dead spaced name:2.0",
		"0 invalid-zero:0.0",
		"201 ",
		"DEAD not-a-target",
		"202 second valid:1.2",
	}, "\r\n")
	mixedPanes, mixedBad := ParsePaneTable(mixed)
	if mixedBad != 3 {
		t.Fatalf("mixed table: got bad=%d, want 3; panes=%v", mixedBad, mixedPanes)
	}
	if len(mixedPanes) != 2 || mixedPanes[200] != "valid spaced name:0.1" || mixedPanes[202] != "second valid:1.2" {
		t.Fatalf("mixed panes = %v", mixedPanes)
	}

	fp := newFakeProc(t)
	fp.add(300, 1, "zsh", "1", "")
	fp.add(301, 300, "codex", "2", "/w/codex", "codex")
	paneInput := "DEAD dead spaced session:0.0\r\n300 live spaced session:3.1\r\n"
	rep, _ := Run(context.Background(), Options{
		Host:        "node-6",
		RegistryDir: t.TempDir(),
		ProcRoot:    fp.root,
		TmuxPanes:   &paneInput,
	})
	if len(rep.Errors) != 0 {
		t.Fatalf("Run reported errors: %v", rep.Errors)
	}
	if len(rep.Sessions) != 1 || rep.Sessions[0].Tmux != "live spaced session:3.1" {
		t.Fatalf("unexpected sessions: %+v", rep.Sessions)
	}
}
