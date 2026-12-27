package discover

import (
	"context"
	"testing"
	"time"
)

// A Claude registry tmux value carries no socket. Run qualifies it from the
// live pane table: a pane on a non-default server gets "<socket>@", a renamed
// session takes the live pane target, and a default-server or pane-less
// session keeps the registry value. Shape Observed on node-1
// (mesh-probe-a on `tmux -L meshprobe`, registry tmux "cwd-a:@1.%1").
func TestRunQualifiesClaudeTmuxSocket(t *testing.T) {
	fp := newFakeProc(t)
	reg := t.TempDir()
	// pane shells (the pane_pid tmux reports) and their claude children
	fp.add(50, 1, "zsh", "1", "")
	fp.add(51, 50, "claude", "2", "")
	fp.add(60, 1, "zsh", "3", "")
	fp.add(61, 60, "claude", "4", "")
	fp.add(70, 1, "zsh", "5", "")
	fp.add(71, 70, "claude", "6", "")
	fp.add(81, 1, "claude", "7", "") // not under any pane
	writeRegistry(t, reg, 51, map[string]any{"sessionId": "sid-51", "name": "probe", "procStart": "2", "tmux": "cwd-a:@1.%1"})
	writeRegistry(t, reg, 61, map[string]any{"sessionId": "sid-61", "name": "plain", "procStart": "4", "tmux": "main:@2.%3"})
	writeRegistry(t, reg, 71, map[string]any{"sessionId": "sid-71", "name": "placed", "procStart": "6", "tmux": "old-name:@4.%5"})
	writeRegistry(t, reg, 81, map[string]any{"sessionId": "sid-81", "name": "gone", "procStart": "7", "tmux": "x:@9.%9"})
	panes := "50 meshprobe@cwd-a:1.0\n60 main:2.0\n70 agent-7@new-name:0.0\n"
	rep, _ := Run(context.Background(), Options{Host: "node-1", RegistryDir: reg, ProcRoot: fp.root, NoCodex: true, TmuxPanes: &panes, Now: func() time.Time { return time.Unix(0, 0) }})
	if len(rep.Errors) != 0 {
		t.Fatalf("errors: %v", rep.Errors)
	}
	want := map[string]string{
		"sid-51": "meshprobe@cwd-a:@1.%1",
		"sid-61": "main:@2.%3",
		"sid-71": "agent-7@new-name:0.0",
		"sid-81": "x:@9.%9",
	}
	if len(rep.Sessions) != len(want) {
		t.Fatalf("sessions = %d, want %d: %+v", len(rep.Sessions), len(want), rep.Sessions)
	}
	for _, s := range rep.Sessions {
		if s.Tmux != want[s.SessionID] {
			t.Errorf("%s tmux = %q, want %q", s.SessionID, s.Tmux, want[s.SessionID])
		}
	}
	sock, target := SplitTmuxTarget(want["sid-51"])
	if sock != "meshprobe" || target != "cwd-a:@1.%1" {
		t.Fatalf("SplitTmuxTarget(qualified) = %q %q", sock, target)
	}
}
