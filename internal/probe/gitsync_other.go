//go:build !unix

package probe

import "os/exec"

// gitOwnProcessGroup has no process groups here: the context kills git itself.
func gitOwnProcessGroup(*exec.Cmd) {}
