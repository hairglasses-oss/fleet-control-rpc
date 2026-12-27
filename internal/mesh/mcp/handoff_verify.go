package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

type boundedCapture struct {
	data     []byte
	overflow bool
}

func (b *boundedCapture) Write(p []byte) (int, error) {
	n := len(p)
	left := (16 << 10) - len(b.data)
	if len(p) > left {
		b.overflow = true
		p = p[:left]
	}
	b.data = append(b.data, p...)
	return n, nil
}

// HandoffVerify composes the installed handoff owner; no monitor logic is copied.
func HandoffVerify(ctx context.Context, plan, bindings, output string) (map[string]any, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return handoffVerify(ctx, filepath.Join(home, ".local/bin/hg-provider-handoff"), plan, bindings, output)
}

func handoffVerify(ctx context.Context, owner, plan, bindings, output string) (map[string]any, error) {
	for _, p := range []string{plan, bindings, output} {
		if !filepath.IsAbs(p) {
			return nil, errors.New("plan, bindings and output must be absolute paths")
		}
	}
	if output == plan || output == bindings {
		return nil, errors.New("output cannot replace an input")
	}
	if _, err := os.Stat(owner); err != nil {
		return nil, errors.New("UNSUPPORTED: installed hg-provider-handoff owner unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, owner, "verify", "--plan", plan, "--bindings", bindings, "--output", output)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr boundedCapture
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		return nil, errors.New("handoff verification timed out; reconcile output receipt before retry")
	}
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return nil, errors.New("handoff owner could not execute")
		}
		code = exit.ExitCode()
	}
	if stdout.overflow || stderr.overflow {
		return nil, errors.New("handoff owner output exceeded bound; receipt qualification UNKNOWN")
	}
	out := map[string]any{"owner": "hg-provider-handoff", "owner_exit": code, "output": output, "task_completion": "UNKNOWN; semantic evidence required"}
	var native map[string]any
	if json.Unmarshal(stdout.data, &native) == nil {
		out["native_result"] = native
	}
	// Native refusal text remains private in its owner; expose only structured status,
	// never arbitrary stderr that could contain source data.
	if code != 0 {
		out["verdict"] = "REFUSED_OR_INCOMPLETE"
	} else {
		out["verdict"] = "OWNER_SUCCEEDED"
	}
	return out, nil
}

var _ io.Writer = (*boundedCapture)(nil)
