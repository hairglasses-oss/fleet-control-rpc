package discover

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsNativeClaudeProcessAcceptsBackgroundTitleAndVersionedExe(t *testing.T) {
	root := t.TempDir()
	mk := func(pid string, exe string) Proc {
		if err := os.MkdirAll(filepath.Join(root, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if exe != "" {
			if err := os.Symlink(exe, filepath.Join(root, pid, "exe")); err != nil {
				t.Fatal(err)
			}
		}
		return Proc{Root: root}
	}
	p := mk("10", "")
	mk("11", "/srv/user/.local/share/claude/versions/2.1.325")
	mk("12", "/usr/bin/python3")

	for _, tc := range []struct {
		name string
		pid  int
		argv []string
		want bool
	}{
		{"claude-real path", 10, []string{"/srv/user/.local/bin/claude-real"}, true},
		{"claude bare", 10, []string{"claude"}, true},
		{"bg title with space", 10, []string{"claude bg-spare", "--bg-spare", "/tmp/x.sock"}, true},
		{"versioned exe, argv0 is the version path", 11, []string{"/srv/user/.local/share/claude/versions/2.1.325"}, true},
		{"unrelated argv0 and exe", 12, []string{"/usr/bin/python3"}, false},
		{"unrelated argv0, no exe link", 10, []string{"/usr/bin/python3"}, false},
		{"title naming another tool", 10, []string{"notclaude bg-spare"}, false},
		{"empty argv", 10, nil, false},
	} {
		if got := IsNativeClaudeProcess(p, tc.pid, tc.argv); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}
