package agent

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// Runner runs a host command (systemd-run, systemctl, tmux, tailscale). Tests
// substitute a FakeRunner; nothing in this package calls exec directly.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// RealRunner runs commands on this host with a per-command timeout.
type RealRunner struct {
	Timeout time.Duration
	NoExec  bool // refuse every command (dry runs)
}

// ErrNoExec is returned by RealRunner when NoExec is set.
var ErrNoExec = errors.New("agent: command execution disabled")

func (r RealRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if r.NoExec {
		return nil, ErrNoExec
	}
	t := r.Timeout
	if t <= 0 {
		t = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}
