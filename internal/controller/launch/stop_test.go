package launch

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// scriptRunner answers each call from a queue and records its argv and timeout.
type scriptRunner struct {
	steps    []scriptStep
	calls    [][]string
	timeouts []time.Duration
}

type scriptStep struct {
	out string
	err error
}

func (r *scriptRunner) next(name string, args []string, d time.Duration) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	r.timeouts = append(r.timeouts, d)
	if len(r.calls) > len(r.steps) {
		return nil, errors.New("unscripted call")
	}
	s := r.steps[len(r.calls)-1]
	return []byte(s.out), s.err
}

func (r *scriptRunner) RunInput(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	return r.next(name, args, 0)
}

func (r *scriptRunner) RunInputFor(_ context.Context, d time.Duration, _ []byte, name string, args ...string) ([]byte, error) {
	return r.next(name, args, d)
}

// exit2 is a real *exec.ExitError with status 2, wrapped the way ExecInputRunner wraps it.
func exitErr(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("no exit error: %v", err)
	}
	return fmt.Errorf("ssh: %w: flag provided but not defined: -ladder", err)
}

const v2Slice = "agent-agent_p-0001"

func v2JSON(slice, verdict string) string {
	return `{"schema":"fleet.stop.v2","unit":"agent-p-0001.scope","slice":"` + slice + `","verdict":"` + verdict + `","steps":[{"step":"SIGNALED","at":"2026-11-12T09:00:00Z"},{"step":"` + verdict + `","at":"2026-11-12T09:00:03Z","detail":"x"}]}`
}

func ladderSliceName() string {
	return agent.LaunchSpec{Kind: agent.KindAgent, PlacementID: "p-0001"}.PlacementSlice()
}

func TestStopLadderArgvAndReply(t *testing.T) {
	r := &scriptRunner{steps: []scriptStep{{out: v2JSON(ladderSliceName(), "CONFIRMED")}}}
	rep, err := (&SSH{Runner: r}).StopLadder(context.Background(), host, agent.KindAgent, "p-0001", 90*time.Second)
	if err != nil || rep.Mode != model.StopModeLadder || rep.Result.Verdict != "CONFIRMED" || len(rep.Result.Steps) != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	want := wantArgv(defOpts, "stop", "--ladder", "--grace", "90s", "--kind", "agent", "--placement-id", "p-0001")
	if len(r.calls) != 1 || !reflect.DeepEqual(r.calls[0], want) {
		t.Fatalf("argv %v\nwant %v", r.calls, want)
	}
	// the ssh round trip outlives the grace: the 60 s default would cut it short
	if r.timeouts[0] != 90*time.Second+ladderSlack {
		t.Fatalf("timeout %v", r.timeouts[0])
	}
}

func TestStopLadderUnknownAndOddVerdicts(t *testing.T) {
	// exit 1 with a reply: the reply is the truth, UNKNOWN passes through
	r := &scriptRunner{steps: []scriptStep{{out: v2JSON(ladderSliceName(), "UNKNOWN"), err: exitErr(t, 1)}}}
	rep, err := (&SSH{Runner: r}).StopLadder(context.Background(), host, agent.KindAgent, "p-0001", 60*time.Second)
	if err != nil || rep.Result.Verdict != "UNKNOWN" || rep.Mode != model.StopModeLadder {
		t.Fatalf("%+v %v", rep, err)
	}
	// a verdict that is not CONFIRMED is UNKNOWN, whatever the word
	r = &scriptRunner{steps: []scriptStep{{out: v2JSON(ladderSliceName(), "STOPPED")}}}
	rep, err = (&SSH{Runner: r}).StopLadder(context.Background(), host, agent.KindAgent, "p-0001", 60*time.Second)
	if err != nil || rep.Result.Verdict != "UNKNOWN" {
		t.Fatalf("%+v %v", rep, err)
	}
}

func TestStopLadderRefusesWrongSubjectAndBadReplies(t *testing.T) {
	cases := map[string]scriptStep{
		"other slice":  {out: v2JSON("agent-agent_other", "CONFIRMED")},
		"wrong schema": {out: `{"schema":"fleet.stop.v1","slice":"x","stopped":true}`},
		"garbage":      {out: "not json"},
		"empty reply":  {out: ""},
		"ssh failure":  {out: "", err: exitErr(t, 255)},
	}
	for name, st := range cases {
		r := &scriptRunner{steps: []scriptStep{st}}
		rep, err := (&SSH{Runner: r}).StopLadder(context.Background(), host, agent.KindAgent, "p-0001", 60*time.Second)
		if err == nil {
			t.Errorf("%s: want error, got %+v", name, rep)
		}
		if len(r.calls) != 1 {
			t.Errorf("%s: %d calls, want 1 (no fallback)", name, len(r.calls))
		}
	}
}

func TestStopLadderRefusesBadInputBeforeAnyCall(t *testing.T) {
	for _, tc := range []struct {
		alias, kind, id string
		grace           time.Duration
	}{
		{"", "agent", "p-0001", time.Minute},
		{"a", "pod", "p-0001", time.Minute},
		{"a", "agent", "X", time.Minute},
		{"a", "agent", "p-0001", 4 * time.Second},
		{"a", "agent", "p-0001", 601 * time.Second},
	} {
		r := &scriptRunner{}
		if _, err := (&SSH{Runner: r}).StopLadder(context.Background(), model.Host{Hid: "h", SSHAlias: tc.alias}, tc.kind, tc.id, tc.grace); err == nil || len(r.calls) != 0 {
			t.Errorf("%+v: err=%v calls=%d", tc, err, len(r.calls))
		}
	}
}

// An agent without --ladder exits 2: the plain v1 stop runs, then the units read
// decides. Slice absent from the read: CONFIRMED v1-fallback.
func TestStopLadderV1FallbackConfirmed(t *testing.T) {
	r := &scriptRunner{steps: []scriptStep{
		{err: exitErr(t, 2)},
		{out: `{"schema":"fleet.stop.v1","stopped":true}`},
		{out: `[{"unit":"agent-other-0001.scope","kind":"agent","placement_id":"other-0001","active":true,"pids":2,"slice":"agent-agent_other_0001.slice"}]`},
	}}
	rep, err := (&SSH{Runner: r}).StopLadder(context.Background(), host, agent.KindAgent, "p-0001", 60*time.Second)
	if err != nil || rep.Mode != model.StopModeV1Fallback || rep.Result.Verdict != "CONFIRMED" || rep.Result.Reason != "v1-fallback" {
		t.Fatalf("%+v %v", rep, err)
	}
	wantCalls := [][]string{
		wantArgv(defOpts, "stop", "--ladder", "--grace", "60s", "--kind", "agent", "--placement-id", "p-0001"),
		wantArgv(defOpts, "stop", "--kind", "agent", "--placement-id", "p-0001"),
		wantArgv(defOpts, "units"),
	}
	if !reflect.DeepEqual(r.calls, wantCalls) {
		t.Fatalf("calls\n got %v\nwant %v", r.calls, wantCalls)
	}
	// an empty units list is a read too
	r = &scriptRunner{steps: []scriptStep{{err: exitErr(t, 2)}, {out: "{}"}, {out: "[]"}}}
	if rep, err := (&SSH{Runner: r}).StopLadder(context.Background(), host, agent.KindAgent, "p-0001", 60*time.Second); err != nil || rep.Result.Verdict != "CONFIRMED" {
		t.Fatalf("%+v %v", rep, err)
	}
}

// Anything but a clean absent read is UNKNOWN, including a v1 stop that said
// "stopped": the exit code of systemctl is not the kernel's answer.
func TestStopLadderV1FallbackUnknown(t *testing.T) {
	stoppedOK := scriptStep{out: `{"schema":"fleet.stop.v1","stopped":true}`}
	cases := map[string][]scriptStep{
		"scope still listed":      {{err: exitErr(t, 2)}, stoppedOK, {out: `[{"unit":"agent-p-0001.scope","kind":"agent","placement_id":"p-0001","active":true,"pids":1}]`}},
		"slice still has a unit":  {{err: exitErr(t, 2)}, stoppedOK, {out: `[{"unit":"agent-zzz.scope","kind":"agent","placement_id":"zzz","active":true,"slice":"` + ladderSliceName() + `"}]`}},
		"units read fails":        {{err: exitErr(t, 2)}, stoppedOK, {err: errors.New("ssh down")}},
		"units reply unparseable": {{err: exitErr(t, 2)}, stoppedOK, {out: "garbled"}},
		"units reply empty":       {{err: exitErr(t, 2)}, stoppedOK, {out: ""}},
		"inactive unit listed":    {{err: exitErr(t, 2)}, stoppedOK, {out: `[{"unit":"agent-p-0001.scope","kind":"agent","placement_id":"p-0001","active":false,"sub_state":"dead"}]`}},
	}
	for name, steps := range cases {
		r := &scriptRunner{steps: steps}
		rep, err := (&SSH{Runner: r}).StopLadder(context.Background(), host, agent.KindAgent, "p-0001", 60*time.Second)
		if err != nil || rep.Mode != model.StopModeV1Fallback || rep.Result.Verdict != "UNKNOWN" {
			t.Errorf("%s: %+v %v", name, rep, err)
		}
		if !strings.HasPrefix(rep.Result.Reason, "v1-fallback") {
			t.Errorf("%s: reason %q", name, rep.Result.Reason)
		}
	}
	// the v1 stop failing is noted, and the read still decides
	r := &scriptRunner{steps: []scriptStep{{err: exitErr(t, 2)}, {err: errors.New("exit 1")}, {out: "[]"}}}
	rep, err := (&SSH{Runner: r}).StopLadder(context.Background(), host, agent.KindAgent, "p-0001", 60*time.Second)
	if err != nil || rep.Result.Verdict != "CONFIRMED" || !strings.Contains(rep.Result.Steps[0].Detail, "failed") {
		t.Fatalf("%+v %v", rep, err)
	}
}
