package agent

import (
	"os"
	"path/filepath"
	"strings"
)

// ToolchainDirs are the per-user directories, relative to $HOME, a placed job
// or agent gets ahead of the inherited PATH when they exist on the host.
//
// The controller runs `fleet-host-agent launch` with a pinned PATH
// ($HOME/.local/bin:/usr/local/bin:/usr/bin:/bin, controller/launch argv) so the
// agent binary always resolves the same way, and a --scope child inherits that
// environment. Observed: `make ci` placed on node-4 exited
// 127 because go is a mise shim there; on node-3 it is in ~/.local/bin. A requester
// cannot know each host's layout, so the host fills it in.
//
// .local/bin stays first so the binaries the pinned PATH resolved (the agent
// itself, op-sa) resolve the same way in the child.
var ToolchainDirs = []string{
	".local/bin",
	".local/share/mise/shims",
	".local/go/bin",
	"go/bin",
	".cargo/bin",
	".local/node/bin",
}

// JobPath returns the PATH a launch child gets: every ToolchainDirs entry that
// is a directory under home, then the inherited PATH, first occurrence kept.
// An empty home returns inherited unchanged.
func JobPath(home, inherited string, isDir func(string) bool) string {
	if home == "" {
		return inherited
	}
	seen := map[string]bool{}
	var out []string
	add := func(d string) {
		if d == "" || seen[d] {
			return
		}
		seen[d] = true
		out = append(out, d)
	}
	for _, rel := range ToolchainDirs {
		d := filepath.Join(home, rel)
		if isDir(d) {
			add(d)
		}
	}
	for _, d := range strings.Split(inherited, string(os.PathListSeparator)) {
		add(d)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// HostJobPath is JobPath for this process: $HOME and $PATH of the launch.
func HostJobPath() string {
	home, _ := os.UserHomeDir()
	return JobPath(home, os.Getenv("PATH"), func(d string) bool {
		fi, err := os.Stat(d)
		return err == nil && fi.IsDir()
	})
}
