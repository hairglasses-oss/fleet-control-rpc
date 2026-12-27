package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func jobPlacement(t *testing.T, s *Store, id string) {
	t.Helper()
	p := newPlacement(id, model.PlQueued, t0)
	p.Kind = "job"
	p.Request.Kind = "job"
	if err := s.CreatePlacement(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(context.Background(), "node-1", id, "node-1/sess-a", "job-"+id+".scope", t0); err != nil {
		t.Fatal(err)
	}
	forceState(t, s, id, model.PlRunning)
}

func endReasonOf(t *testing.T, s *Store, id string) string {
	t.Helper()
	p, err := s.Placement(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.EndReason
}

func TestReceiptEndReason(t *testing.T) {
	cases := []struct {
		name, state, scope, sig, want string
	}{
		{"scope timeout beats the signal", model.PlRunning, "timeout", "SIGHUP", EndMaxRuntime},
		{"oom kill", model.PlRunning, "oom-kill", "SIGKILL", EndOOMKill},
		{"other scope failure", model.PlRunning, "exit-code", "", "scope_failed:exit-code"},
		{"signal with no scope verdict", model.PlRunning, "", "SIGTERM", "signal:SIGTERM"},
		{"own exit code, even 129", model.PlRunning, "", "", EndExited},
		{"success result is not a failure", model.PlExited, "success", "", EndExited},
		{"stopped keeps stopped", model.PlCancelled, "timeout", "SIGHUP", EndStopped},
		{"preempted keeps preempted", model.PlPreempted, "", "SIGTERM", EndPreempted},
	}
	for _, c := range cases {
		r := accounting.ExitReceipt{ScopeResult: c.scope, Signal: c.sig, ExitCode: 129}
		if got := receiptEndReason(c.state, r); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// TestEndReasonMaxRuntime: the live case from node-4 (placement
// 01arz3ndektsv4rrffq69g5fa1): a job killed at max_runtime_s whose receipt says
// exit 129. The row says max_runtime, a replay with no scope_result is still
// accepted and does not change it.
func TestEndReasonMaxRuntime(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	jobPlacement(t, s, "overrun-job")
	r := accounting.ExitReceipt{
		Schema: accounting.ExitSchema, PlacementID: "overrun-job", Unit: "job-overrun-job.scope",
		StartedAt: t0, EndedAt: t0.Add(time.Minute), ExitCode: 129, Signal: "SIGHUP", ScopeResult: "timeout",
	}
	if err := s.RecordJobExit(ctx, "node-1", r, nil, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := endReasonOf(t, s, "overrun-job"); got != EndMaxRuntime {
		t.Fatalf("end_reason %q, want %q", got, EndMaxRuntime)
	}
	r.ScopeResult = ""
	if err := s.RecordJobExit(ctx, "node-1", r, nil, t0.Add(3*time.Minute)); err != nil {
		t.Fatalf("replay without scope_result refused: %v", err)
	}
	if got := endReasonOf(t, s, "overrun-job"); got != EndMaxRuntime {
		t.Fatalf("replay changed end_reason to %q", got)
	}
}

// TestEndReasonReceiptReplacesAbsence: an absence settle writes unit_absent;
// the receipt that arrives afterwards says what really happened.
func TestEndReasonReceiptReplacesAbsence(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	jobPlacement(t, s, "absent-job")
	if err := s.Release(ctx, "absent-job", "unit_absent", nil, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := endReasonOf(t, s, "absent-job"); got != "unit_absent" {
		t.Fatalf("after Release: %q", got)
	}
	r := accounting.ExitReceipt{
		Schema: accounting.ExitSchema, PlacementID: "absent-job", Unit: "job-absent-job.scope",
		StartedAt: t0, EndedAt: t0.Add(time.Minute), ExitCode: 129,
	}
	if err := s.RecordJobExit(ctx, "node-1", r, nil, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := endReasonOf(t, s, "absent-job"); got != EndExited {
		t.Fatalf("a job exiting 129 on its own reads %q, want %q", got, EndExited)
	}
}

// TestEndReasonStopKept: a stopped job keeps "stopped" though its receipt
// shows the signal the stop sent.
func TestEndReasonStopKept(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	jobPlacement(t, s, "stop-job")
	if err := s.Release(ctx, "stop-job", "stopped", nil, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	r := accounting.ExitReceipt{
		Schema: accounting.ExitSchema, PlacementID: "stop-job", Unit: "job-stop-job.scope",
		StartedAt: t0, EndedAt: t0.Add(time.Minute), ExitCode: 143, Signal: "SIGTERM",
	}
	if err := s.RecordJobExit(ctx, "node-1", r, nil, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	p, err := s.Placement(ctx, "stop-job")
	if err != nil || p.State != model.PlCancelled || p.EndReason != EndStopped {
		t.Fatalf("state %s end_reason %q err %v", p.State, p.EndReason, err)
	}
}

func TestEndReasonBadValuesRefused(t *testing.T) {
	base := accounting.ExitReceipt{
		Schema: accounting.ExitSchema, PlacementID: "bad-job", Unit: "job-bad-job.scope",
		StartedAt: t0, EndedAt: t0.Add(time.Minute),
	}
	for _, mut := range []func(*accounting.ExitReceipt){
		func(r *accounting.ExitReceipt) { r.Signal = "hangup" },
		func(r *accounting.ExitReceipt) { r.Signal = "SIGHUP; rm" },
		func(r *accounting.ExitReceipt) { r.ScopeResult = "Timeout" },
	} {
		r := base
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("receipt %+v validated", r)
		}
	}
}
