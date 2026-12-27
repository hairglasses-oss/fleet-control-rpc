//go:build unix

package probe

import (
	"os/exec"
	"syscall"
)

// gitOwnProcessGroup starts cmd in its own process group and makes the context
// kill the whole group, so a credential helper that git spawned dies with it.
func gitOwnProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
