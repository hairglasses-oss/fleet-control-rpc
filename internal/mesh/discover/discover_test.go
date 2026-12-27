package discover

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// fakeProc builds a procfs fixture: <root>/<pid>/{stat,comm,cmdline} and a
// cwd symlink when cwd != "".
type fakeProc struct {
	t    *testing.T
	root string
}

func newFakeProc(t *testing.T) fakeProc {
	t.Helper()
	return fakeProc{t: t, root: t.TempDir()}
}

func (f fakeProc) add(pid, ppid int, comm, start, cwd string, argv ...string) {
	f.t.Helper()
	d := filepath.Join(f.root, strconv.Itoa(pid))
	if err := os.MkdirAll(d, 0o755); err != nil {
		f.t.Fatal(err)
	}
	// Real layout: pid (comm) state ppid pgrp session tty tpgid flags minflt
	// cminflt majflt cmajflt utime stime cutime cstime priority nice threads
	// itrealvalue starttime ...; comm with a space to prove the ')' parse.
	stat := strconv.Itoa(pid) + " (" + comm + ") S " + strconv.Itoa(ppid) + " 1 1 0 -1 4194560 10 0 0 0 5 5 0 0 20 0 1 0 " + start + " 1000 100 18446744073709551615\n"
	must(f.t, os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o644))
	must(f.t, os.WriteFile(filepath.Join(d, "comm"), []byte(comm+"\n"), 0o644))
	var cl []byte
	for _, a := range argv {
		cl = append(cl, a...)
		cl = append(cl, 0)
	}
	must(f.t, os.WriteFile(filepath.Join(d, "cmdline"), cl, 0o644))
	if cwd != "" {
		must(f.t, os.Symlink(cwd, filepath.Join(d, "cwd")))
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeRegistry(t *testing.T, dir string, pid int, fields map[string]any) string {
	t.Helper()
	fields["pid"] = pid
	b, _ := json.Marshal(fields)
	p := filepath.Join(dir, strconv.Itoa(pid)+".json")
	must(t, os.WriteFile(p, b, 0o600))
	return p
}

func listenSock(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
}

func TestStartTimeParsesCommWithSpaces(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(42, 1, "claude real)", "35042636", "")
	got, err := Proc{Root: fp.root}.StartTime(42)
	if err != nil || got != "35042636" {
		t.Fatalf("StartTime = %q, %v", got, err)
	}
	pp, err := Proc{Root: fp.root}.PPID(42)
	if err != nil || pp != 1 {
		t.Fatalf("PPID = %d, %v", pp, err)
	}
}

func TestAliveThreeOutcomes(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(10, 1, "claude", "100", "")
	p := Proc{Root: fp.root}
	if ok, err := p.Alive(10, "100"); !ok || err != nil {
		t.Fatalf("live pid: %v %v", ok, err)
	}
	if ok, err := p.Alive(10, "999"); ok || err != nil {
		t.Fatalf("reused pid must read dead: %v %v", ok, err)
	}
	if ok, err := p.Alive(11, "100"); ok || err != nil {
		t.Fatalf("missing pid must read dead, no error: %v %v", ok, err)
	}
	// Unreadable stat is UNKNOWN (error), never "dead".
	must(t, os.MkdirAll(filepath.Join(fp.root, "12"), 0o755))
	must(t, os.WriteFile(filepath.Join(fp.root, "12", "stat"), []byte("garbage"), 0o644))
	if _, err := p.Alive(12, "100"); err == nil {
		t.Fatal("garbage stat must be an error")
	}
}

func TestClaudeRegistryFilters(t *testing.T) {
	fp := newFakeProc(t)
	reg := t.TempDir()
	sockDir := t.TempDir()
	now := time.Date(2026, 11, 7, 18, 0, 0, 0, time.UTC)

	// live: pid alive, starttime matches, socket listening
	fp.add(100, 1, "claude", "111", "/w/a")
	s100 := filepath.Join(sockDir, "100.sock")
	listenSock(t, s100)
	writeRegistry(t, reg, 100, map[string]any{"sessionId": "sid-100", "name": "api-worker", "nameSource": "user", "kind": "interactive", "status": "idle", "messagingSocketPath": s100, "cwd": "/w/a", "procStart": "111", "tmux": "a:1.1"})
	// dead: pid gone
	writeRegistry(t, reg, 101, map[string]any{"sessionId": "sid-101", "name": "gone", "messagingSocketPath": filepath.Join(sockDir, "101.sock"), "procStart": "5"})
	// reused: pid alive with a different starttime
	fp.add(102, 1, "bash", "222", "")
	writeRegistry(t, reg, 102, map[string]any{"sessionId": "sid-102", "name": "reused", "messagingSocketPath": filepath.Join(sockDir, "102.sock"), "procStart": "111"})
	// alive but socket path is a regular file
	fp.add(103, 1, "claude", "333", "")
	f103 := filepath.Join(sockDir, "103.sock")
	must(t, os.WriteFile(f103, nil, 0o600))
	writeRegistry(t, reg, 103, map[string]any{"sessionId": "sid-103", "name": "notsock", "messagingSocketPath": f103, "procStart": "333"})
	// alive, bare mode: no socket path at all -> inbox none, still listed
	fp.add(104, 1, "claude", "444", "")
	writeRegistry(t, reg, 104, map[string]any{"sessionId": "sid-104", "name": "bare", "procStart": "444"})
	// alive spare-pool row and alive parked row: hidden by default
	fp.add(108, 1, "claude", "888", "")
	writeRegistry(t, reg, 108, map[string]any{"sessionId": "sid-108", "name": "deadbeef", "kind": "bg", "spare": true, "jobId": "deadbeef", "procStart": "888"})
	fp.add(109, 1, "claude", "999", "")
	s109 := filepath.Join(sockDir, "109.sock")
	listenSock(t, s109)
	writeRegistry(t, reg, 109, map[string]any{"sessionId": "sid-109", "name": "fleet-x", "nameSource": "user", "parkedJobId": "5cafe", "messagingSocketPath": s109, "procStart": "999"})
	// parkedJobId explicitly null is NOT parked
	fp.add(110, 1, "claude", "1010", "")
	writeRegistry(t, reg, 110, map[string]any{"sessionId": "sid-110", "name": "unparked", "parkedJobId": nil, "procStart": "1010"})
	// filename/pid mismatch
	must(t, os.WriteFile(filepath.Join(reg, "105.json"), []byte(`{"pid":106,"sessionId":"x","procStart":"1"}`), 0o600))
	// not json, and a .key sibling that must be ignored
	must(t, os.WriteFile(filepath.Join(reg, "107.json"), []byte(`{`), 0o600))
	must(t, os.WriteFile(filepath.Join(reg, "100.deadbeef.key"), []byte("secret"), 0o600))

	live, skipped, err := Claude(ClaudeOptions{RegistryDir: reg, Proc: Proc{Root: fp.root}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 4 {
		t.Fatalf("live = %d, want 4: %+v", len(live), live)
	}
	if live[3].SessionID != "sid-110" || live[3].Parked {
		t.Fatalf("row 110 (parkedJobId null) must publish: %+v", live[3])
	}
	if live[0].SessionID != "sid-100" || live[0].Inbox != InboxUDS || live[0].SocketPath != s100 || live[0].Name != "api-worker" || live[0].Tmux != "a:1.1" {
		t.Fatalf("row 100: %+v", live[0])
	}
	if live[1].SessionID != "sid-103" || live[1].Inbox != InboxNone {
		t.Fatalf("row 103 (stale socket path) must publish with inbox none: %+v", live[1])
	}
	if live[2].SessionID != "sid-104" || live[2].Inbox != InboxNone {
		t.Fatalf("row 104: %+v", live[2])
	}
	reasons := map[string]string{}
	for _, s := range skipped {
		reasons[filepath.Base(s.Source)] = s.Reason
	}
	want := map[string]string{
		"101.json": "pid dead or reused (starttime mismatch)",
		"102.json": "pid dead or reused (starttime mismatch)",
		"105.json": "filename pid 105 != pid field 106",
		"108.json": "spare pool process (unclaimed bg-spare), hidden like ListAgents",
		"109.json": "parked (parkedJobId set), hidden like ListAgents",
	}
	for f, r := range want {
		if reasons[f] != r {
			t.Errorf("%s: reason %q, want %q", f, reasons[f], r)
		}
	}
	if _, ok := reasons["107.json"]; !ok {
		t.Error("107.json: unparsable row must be reported")
	}
	// Published rows must not carry the socket path.
	b, _ := json.Marshal(live[0].Session)
	if containsBytes(b, []byte(sockDir)) {
		t.Fatalf("published session leaks socket path: %s", b)
	}
}

func TestClaudeIncludeHidden(t *testing.T) {
	fp := newFakeProc(t)
	reg := t.TempDir()
	fp.add(108, 1, "claude", "888", "")
	writeRegistry(t, reg, 108, map[string]any{"sessionId": "sid-108", "name": "deadbeef", "kind": "bg", "spare": true, "jobId": "deadbeef", "procStart": "888"})
	fp.add(109, 1, "claude", "999", "")
	writeRegistry(t, reg, 109, map[string]any{"sessionId": "sid-109", "name": "fleet-x", "parkedJobId": "5cafe", "procStart": "999"})
	live, skipped, err := Claude(ClaudeOptions{RegistryDir: reg, Proc: Proc{Root: fp.root}, IncludeHidden: true}, time.Now())
	if err != nil || len(skipped) != 0 || len(live) != 2 {
		t.Fatalf("live=%d skipped=%v err=%v", len(live), skipped, err)
	}
	if !live[0].Spare || live[0].JobID != "deadbeef" || !live[1].Parked {
		t.Fatalf("flags: %+v %+v", live[0].Session, live[1].Session)
	}
}

func TestClaudeRegistryMissingIsError(t *testing.T) {
	_, _, err := Claude(ClaudeOptions{RegistryDir: filepath.Join(t.TempDir(), "nope"), Proc: Proc{Root: t.TempDir()}}, time.Now())
	if err == nil {
		t.Fatal("missing registry must be an error, not an empty fleet")
	}
}

func TestCodexScan(t *testing.T) {
	fp := newFakeProc(t)
	// tmux pane shell 500 -> codex 501 ; codex 600 without a pane ; codexkit wrapper 700 ; codex exec 800
	fp.add(500, 1, "zsh", "1", "", "zsh")
	fp.add(501, 500, "codex", "2", "/w/codex", "/home/x/.local/bin/codex", "--model", "gpt-5")
	fp.add(600, 1, "codex", "3", "", "codex")
	fp.add(700, 1, "codexkit-mcp", "4", "", "/home/x/.cache/codexkit-mcp/bin/codexkit-mcp")
	fp.add(800, 1, "codex", "5", "", "codex", "exec", "ls")
	panes, bad := ParsePaneTable("500 lane-a:1.1\n501x bogus\n\n")
	if bad != 1 || panes[500] != "lane-a:1.1" {
		t.Fatalf("pane table: %v bad=%d", panes, bad)
	}
	now := time.Now()
	live, skipped, err := Codex(CodexOptions{Proc: Proc{Root: fp.root}, Panes: panes, Host: "node-2", Skip: skipCodexWrappers}, now)
	if err != nil || len(skipped) != 0 {
		t.Fatalf("err=%v skipped=%v", err, skipped)
	}
	if len(live) != 2 {
		t.Fatalf("live = %+v", live)
	}
	by := map[int]Local{}
	for _, l := range live {
		by[l.PID] = l
	}
	if r := by[501]; r.Inbox != InboxTmux || r.Tmux != "lane-a:1.1" || r.Name != "lane-a" || r.Cwd != "/w/codex" || r.SessionID != "codex:node-2:501:2" || r.PaneTarget != "lane-a:1.1" {
		t.Fatalf("501: %+v", r)
	}
	if r := by[600]; r.Inbox != InboxNone || r.Name != "codex-600" || r.NameSource != "pid" {
		t.Fatalf("600: %+v", r)
	}
}

func TestRunCombinesAndSorts(t *testing.T) {
	fp := newFakeProc(t)
	reg := t.TempDir()
	sockDir := t.TempDir()
	fp.add(300, 1, "claude", "7", "")
	s := filepath.Join(sockDir, "300.sock")
	listenSock(t, s)
	writeRegistry(t, reg, 300, map[string]any{"sessionId": "sid-300", "name": "n", "messagingSocketPath": s, "procStart": "7"})
	fp.add(200, 1, "codex", "8", "", "codex")
	empty := ""
	fixed := time.Date(2026, 11, 7, 18, 30, 0, 0, time.UTC)
	rep, locals := Run(context.Background(), Options{Host: "node-2", RegistryDir: reg, ProcRoot: fp.root, TmuxPanes: &empty, Now: func() time.Time { return fixed }})
	if len(rep.Errors) != 0 {
		t.Fatalf("errors: %v", rep.Errors)
	}
	if rep.Schema != Schema || rep.Host != "node-2" || !rep.ObservedAt.Equal(fixed) {
		t.Fatalf("header: %+v", rep)
	}
	if len(rep.Sessions) != 2 || rep.Sessions[0].Tool != ToolClaude || rep.Sessions[1].Tool != ToolCodex {
		t.Fatalf("order: %+v", rep.Sessions)
	}
	if locals[0].SocketPath != s {
		t.Fatalf("local detail lost: %+v", locals[0])
	}
}

func TestRunReportsUnreadableRegistry(t *testing.T) {
	empty := ""
	rep, _ := Run(context.Background(), Options{Host: "h", RegistryDir: filepath.Join(t.TempDir(), "absent"), ProcRoot: t.TempDir(), TmuxPanes: &empty})
	if len(rep.Errors) == 0 {
		t.Fatal("an unreadable registry must surface in Errors")
	}
}

func containsBytes(b, sub []byte) bool {
	return len(sub) > 0 && len(b) >= len(sub) && (string(b) != "" && indexBytes(b, sub) >= 0)
}

func indexBytes(b, sub []byte) int {
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == string(sub) {
			return i
		}
	}
	return -1
}
