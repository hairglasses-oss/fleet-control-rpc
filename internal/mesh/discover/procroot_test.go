package discover

import (
	"context"
	"os"
	"testing"
	"time"
)

// Run with no ProcRoot must walk the real /proc. The earlier tmux-socket test
// always set a fake ProcRoot, so it passed while production (ProcRoot "")
// read "/<pid>/stat" and never qualified a Claude pane. This test registers
// the test process itself as a Claude session and puts its real parent pid in
// the pane table on a non-default socket.
func TestRunDefaultProcRootWalksRealProc(t *testing.T) {
	pid, ppid := os.Getpid(), os.Getppid()
	if ppid <= 1 {
		t.Skipf("test process parent is pid %d; no pane shell to walk to", ppid)
	}
	start, err := Proc{Root: "/proc"}.StartTime(pid)
	if err != nil {
		t.Skipf("no readable /proc on this host: %v", err)
	}
	reg := t.TempDir()
	writeRegistry(t, reg, pid, map[string]any{"sessionId": "sid-self", "name": "self", "procStart": start, "tmux": "self-pane:@1.%1"})
	panes := itoa(ppid) + " sockx@self-pane:1.0\n"
	rep, _ := Run(context.Background(), Options{Host: "h", RegistryDir: reg, NoCodex: true, NoAgy: true, TmuxPanes: &panes, Now: func() time.Time { return time.Unix(0, 0) }})
	if len(rep.Sessions) != 1 {
		t.Fatalf("sessions = %+v, skipped = %+v, errors = %v", rep.Sessions, rep.Skipped, rep.Errors)
	}
	if got := rep.Sessions[0].Tmux; got != "sockx@self-pane:@1.%1" {
		t.Fatalf("tmux = %q, want sockx@self-pane:@1.%%1 (ppid walk over the real /proc)", got)
	}
}
