// Package launch is the controller's model.Launcher: it runs
// `fleet-host-agent launch` on a host over ssh with the spec on stdin
// and maps the agent's reply, or a transport
// failure, to an agent.LaunchResult. It never reads a secret value: the spec
// carries op:// references and plain values only.
package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// DefaultTimeout bounds one ssh round trip when ExecInputRunner.Timeout is 0.
const DefaultTimeout = 60 * time.Second

// stderrKeep is how much of a failed command's stderr goes into the error.
const stderrKeep = 400

// placementRe is the agent's own placement id rule (internal/agent/launch.go).
var placementRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{3,63}$`)

// InputRunner runs one command with stdin and returns its stdout. A non-zero
// exit returns the stdout together with the error.
type InputRunner interface {
	RunInput(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
}

// ExecInputRunner is the real InputRunner (os/exec).
type ExecInputRunner struct {
	Timeout time.Duration
}

// RunInput implements InputRunner.
func (r ExecInputRunner) RunInput(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	return r.RunInputFor(ctx, r.Timeout, stdin, name, args...)
}

// timedRunner is an InputRunner that can run one command under its own
// timeout instead of its default: the stop ladder waits up to its grace, which
// the 60 s round-trip default would cut short.
type timedRunner interface {
	RunInputFor(ctx context.Context, timeout time.Duration, stdin []byte, name string, args ...string) ([]byte, error)
}

// RunInputFor is RunInput with an explicit timeout (0: DefaultTimeout).
func (r ExecInputRunner) RunInputFor(ctx context.Context, d time.Duration, stdin []byte, name string, args ...string) ([]byte, error) {
	if d <= 0 {
		d = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.Bytes()
		if len(msg) > stderrKeep {
			msg = msg[:stderrKeep]
		}
		return stdout.Bytes(), fmt.Errorf("%s: %w: %s", name, err, bytes.TrimSpace(msg))
	}
	return stdout.Bytes(), nil
}

// SSH implements model.Launcher over ssh.
type SSH struct {
	Runner     InputRunner
	SSHOptions []string
	// Exclude is the placement exclusion, checked again here so an
	// excluded host is refused even if a caller skipped placement. Its zero
	// value still applies the compiled-in rules.
	Exclude exclude.Policy
}

var _ model.Launcher = (*SSH)(nil)

func (l *SSH) opts() []string {
	if l.SSHOptions == nil {
		return []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}
	}
	return l.SSHOptions
}

func (l *SSH) argv(alias string, tail ...string) []string {
	out := []string{"ssh"}
	out = append(out, l.opts()...)
	out = append(out, alias, "--", "env", `PATH=$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin`, agent.Flag+"=1", "fleet-host-agent")
	return append(out, tail...)
}

// Argv returns the ssh argv Launch (dryRun false) or LaunchDryRun (true) runs
// for h, with the default ssh options.
func Argv(h model.Host, dryRun bool) []string {
	return (&SSH{}).argv(h.SSHAlias, launchTail(dryRun)...)
}

// Launch runs the spec on h.
func (l *SSH) Launch(ctx context.Context, h model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	return l.launch(ctx, h, spec, false)
}

// LaunchDryRun runs the spec with --dry-run: the agent builds the argv and
// executes nothing.
func (l *SSH) LaunchDryRun(ctx context.Context, h model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	return l.launch(ctx, h, spec, true)
}

func (l *SSH) launch(ctx context.Context, h model.Host, spec agent.LaunchSpec, dryRun bool) (agent.LaunchResult, error) {
	res := agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: spec.Unit()}
	if why, excluded := l.Exclude.Check(h); excluded {
		res.State = "refused"
		res.Reason = "host " + h.Hid + " " + why
		return res, errors.New(res.Reason)
	}
	if h.SSHAlias == "" {
		res.State = "refused"
		res.Reason = "host " + h.Hid + " has no ssh alias"
		return res, errors.New(res.Reason)
	}
	stdin, err := json.Marshal(spec)
	if err != nil {
		res.State = "refused"
		res.Reason = "marshal spec: " + err.Error()
		return res, err
	}
	argv := l.argv(h.SSHAlias, launchTail(dryRun)...)
	out, runErr := l.Runner.RunInput(ctx, stdin, argv[0], argv[1:]...)
	if len(bytes.TrimSpace(out)) == 0 {
		if runErr == nil {
			runErr = errors.New("empty reply")
		}
		res.State = "unknown"
		res.Reason = "transport: " + runErr.Error()
		return res, runErr
	}
	var got agent.LaunchResult
	if err := json.Unmarshal(out, &got); err != nil || got.Schema != agent.SchemaLaunch {
		res.State = "unknown"
		res.Reason = "unparseable reply"
		if err == nil {
			err = fmt.Errorf("reply schema %q, want %q", got.Schema, agent.SchemaLaunch)
		}
		return res, fmt.Errorf("launch %s: %w", spec.Unit(), err)
	}
	// The agent's refused/failed verdict is a result, not a transport failure.
	return got, nil
}

func launchTail(dryRun bool) []string {
	if dryRun {
		return []string{"launch", "--dry-run"}
	}
	return []string{"launch"}
}

// Stop stops the placement's slice on h.
func (l *SSH) Stop(ctx context.Context, h model.Host, kind, placementID string) error {
	if h.SSHAlias == "" {
		return errors.New("host " + h.Hid + " has no ssh alias")
	}
	if kind != agent.KindAgent && kind != agent.KindJob {
		return fmt.Errorf("stop: kind %q must be agent or job", kind)
	}
	if !placementRe.MatchString(placementID) {
		return fmt.Errorf("stop: placement id %q does not match %s", placementID, placementRe)
	}
	argv := l.argv(h.SSHAlias, "stop", "--kind", kind, "--placement-id", placementID)
	if _, err := l.Runner.RunInput(ctx, nil, argv[0], argv[1:]...); err != nil {
		return fmt.Errorf("stop %s-%s on %s: %w", kind, placementID, h.Hid, err)
	}
	return nil
}
