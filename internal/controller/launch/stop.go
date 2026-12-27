package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// ladderSlack is the time over the grace that one `stop --ladder` round trip
// may take: two reads, the signal, the 10 s kill window and the cleanup stop.
const ladderSlack = 45 * time.Second

var _ model.StopLadderLauncher = (*SSH)(nil)

// run runs argv with the given timeout when the runner supports one.
func (l *SSH) runFor(ctx context.Context, d time.Duration, argv []string) ([]byte, error) {
	if tr, ok := l.Runner.(timedRunner); ok {
		return tr.RunInputFor(ctx, d, nil, argv[0], argv[1:]...)
	}
	return l.Runner.RunInput(ctx, nil, argv[0], argv[1:]...)
}

// exitCode returns the process exit status carried by err, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// StopLadder runs `fleet-host-agent stop --ladder --grace Ns` on h and returns
// the host's fleet.stop.v2 result. A host agent that predates --ladder refuses
// the flag (exit 2, no reply): the stop then falls back to the plain v1 stop and
// the outcome is confirmed by a read of the host's units, never by the exit
// code of the stop. Anything not proven is UNKNOWN.
func (l *SSH) StopLadder(ctx context.Context, h model.Host, kind, placementID string, grace time.Duration) (model.StopReply, error) {
	if h.SSHAlias == "" {
		return model.StopReply{}, errors.New("host " + h.Hid + " has no ssh alias")
	}
	if kind != agent.KindAgent && kind != agent.KindJob {
		return model.StopReply{}, fmt.Errorf("stop: kind %q must be agent or job", kind)
	}
	if !placementRe.MatchString(placementID) {
		return model.StopReply{}, fmt.Errorf("stop: placement id %q does not match %s", placementID, placementRe)
	}
	if grace < agent.StopGraceMin || grace > agent.StopGraceMax {
		return model.StopReply{}, fmt.Errorf("stop: grace %s outside %s..%s", grace, agent.StopGraceMin, agent.StopGraceMax)
	}
	argv := l.argv(h.SSHAlias, "stop", "--ladder", "--grace", fmt.Sprintf("%ds", int(grace/time.Second)),
		"--kind", kind, "--placement-id", placementID)
	out, runErr := l.runFor(ctx, grace+ladderSlack, argv)
	if len(bytes.TrimSpace(out)) == 0 {
		if runErr != nil && exitCode(runErr) == 2 {
			return l.stopV1Fallback(ctx, h, kind, placementID)
		}
		if runErr == nil {
			runErr = errors.New("empty reply")
		}
		return model.StopReply{}, fmt.Errorf("stop --ladder %s-%s on %s: %w", kind, placementID, h.Hid, runErr)
	}
	var res agent.StopResult
	if err := json.Unmarshal(out, &res); err != nil || res.Schema != agent.SchemaStopV2 {
		if err == nil {
			err = fmt.Errorf("reply schema %q, want %q", res.Schema, agent.SchemaStopV2)
		}
		return model.StopReply{}, fmt.Errorf("stop --ladder %s-%s on %s: unparseable reply: %w", kind, placementID, h.Hid, err)
	}
	want := agent.LaunchSpec{Kind: kind, PlacementID: placementID}.PlacementSlice()
	if res.Slice != want {
		// A reply about another slice proves nothing about this one.
		return model.StopReply{}, fmt.Errorf("stop --ladder %s-%s on %s: reply is for slice %q, want %q", kind, placementID, h.Hid, res.Slice, want)
	}
	if res.Verdict != agent.StopConfirmed {
		res.Verdict = agent.StopUnknown // anything but CONFIRMED is UNKNOWN
	}
	return model.StopReply{Mode: model.StopModeLadder, Result: res}, nil
}

// stopV1Fallback is the stop for an agent without --ladder: the plain v1 stop,
// then a read of `fleet-host-agent units`. The slice is CONFIRMED gone only when
// that read parses and shows neither the placement's scope nor any unit under
// its slice; the v1 stop's own exit code decides nothing. The read is weaker
// than the ladder's (it sees agent-*/job-* scopes, not the cgroup), and the
// result says so in its mode.
func (l *SSH) stopV1Fallback(ctx context.Context, h model.Host, kind, placementID string) (model.StopReply, error) {
	spec := agent.LaunchSpec{Kind: kind, PlacementID: placementID}
	res := agent.StopResult{Schema: agent.SchemaStopV2, Unit: spec.Unit(), Slice: spec.PlacementSlice(), Verdict: agent.StopUnknown, Steps: []agent.StopStep{}}
	step := func(name, detail string) {
		res.Steps = append(res.Steps, agent.StopStep{Step: name, At: time.Now().UTC(), Detail: detail})
	}
	stopErr := l.Stop(ctx, h, kind, placementID)
	if stopErr != nil {
		step(agent.StopSignaled, "v1-fallback: agent predates --ladder; plain systemctl stop failed: "+stopErr.Error())
	} else {
		step(agent.StopSignaled, "v1-fallback: agent predates --ladder; plain systemctl stop (no grace window)")
	}
	finish := func(verdict, detail string) (model.StopReply, error) {
		res.Verdict, res.Reason = verdict, detail
		step(verdict, detail)
		return model.StopReply{Mode: model.StopModeV1Fallback, Result: res}, nil
	}
	argv := l.argv(h.SSHAlias, "units")
	out, err := l.runFor(ctx, DefaultTimeout, argv)
	if err != nil {
		return finish(agent.StopUnknown, "v1-fallback: units read failed: "+err.Error())
	}
	var units []agent.UnitState
	if err := json.Unmarshal(bytes.TrimSpace(out), &units); err != nil {
		return finish(agent.StopUnknown, "v1-fallback: units reply unparseable: "+err.Error())
	}
	for _, u := range units {
		if (u.Kind == kind && u.PlacementID == placementID) || u.Slice == res.Slice {
			return finish(agent.StopUnknown, fmt.Sprintf("v1-fallback: unit %s is still listed (active=%t, sub=%s)", u.Unit, u.Active, u.SubState))
		}
	}
	return finish(agent.StopConfirmed, "v1-fallback")
}
