package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/launch"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// An unproven stop settles nothing: the placement keeps its state, seat and
// lock, whatever the way it was unproven (UNKNOWN verdict, transport error). A
// second POST is then allowed and a proven one settles.
func TestStopUnknownKeepsStateAndSeat(t *testing.T) {
	for name, first := range map[string]func(context.Context, int) (model.StopReply, error){
		"unknown verdict": func(context.Context, int) (model.StopReply, error) {
			return unknownReply("still populated 10s after cgroup.kill"), nil
		},
		"transport error": func(context.Context, int) (model.StopReply, error) {
			return model.StopReply{}, errors.New("ssh: connection refused")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, ll := stopRig(t, func(ctx context.Context, n int) (model.StopReply, error) {
				if n == 1 {
					return first(ctx, n)
				}
				return confirmedReply(), nil
			})
			id := r.runPlacement(func(m map[string]any) { m["kind"] = "job"; m["lock_repo"] = "repo-u" })
			if c, b := r.stop(addrNode1, id, nil); c != 202 {
				t.Fatalf("stop: %d %v", c, b)
			}
			sb := r.waitStop(id)
			if sb.State != model.StopUnknown || sb.EndedAt == nil {
				t.Fatalf("block %+v", sb)
			}
			if last := sb.Steps[len(sb.Steps)-1]; last.Step != "UNKNOWN" || last.Detail == "" {
				t.Fatalf("last step %+v", last)
			}
			p := r.get(id)
			if p.State != model.PlRunning || p.EndedAt != nil || r.seatsFree("node-1") != 1 || r.lockHolder("repo-u") != id {
				t.Fatalf("an unproven stop settled: %s seats=%d lock=%q", p.State, r.seatsFree("node-1"), r.lockHolder("repo-u"))
			}
			// retry after UNKNOWN is allowed (and the default grace is 60 s)
			if c, b := r.stop(addrNode1, id, nil); c != 202 {
				t.Fatalf("retry: %d %v", c, b)
			}
			deadline := time.Now().Add(10 * time.Second)
			for r.get(id).State != model.PlCancelled && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if r.get(id).State != model.PlCancelled || r.seatsFree("node-1") != 2 || r.lockHolder("repo-u") != "" {
				t.Fatal("proven retry did not settle")
			}
			if ll.nCalls() != 2 || ll.calls[1].Grace != 60*time.Second {
				t.Fatalf("calls %+v", ll.calls)
			}
		})
	}
}

// The heartbeat noticing the absent unit first ends the placement EXITED; the
// stop still records CONFIRMED and does not rewrite the end.
func TestStopConfirmedAfterPlacementAlreadyEnded(t *testing.T) {
	var r *qrig
	var id string
	r, _ = stopRig(t, func(context.Context, int) (model.StopReply, error) {
		r.free(id)
		return confirmedReply(), nil
	})
	id = r.runPlacement(nil)
	if c, b := r.stop(addrNode1, id, nil); c != 202 {
		t.Fatalf("%d %v", c, b)
	}
	sb := r.waitStop(id)
	if sb.State != model.StopConfirmed || !strings.Contains(sb.Steps[len(sb.Steps)-1].Detail, "already EXITED") {
		t.Fatalf("block %+v", sb)
	}
	if p := r.get(id); p.State != model.PlExited {
		t.Fatalf("state %s", p.State)
	}
}

// The ladder outlives the request that started it, and is bounded by the grace
// plus 60 s.
func TestStopLadderSurvivesRequestAndIsBounded(t *testing.T) {
	var ctxErr error
	var dl time.Time
	r, ll := stopRig(t, func(ctx context.Context, n int) (model.StopReply, error) {
		ctxErr = ctx.Err()
		dl, _ = ctx.Deadline()
		return confirmedReply(), nil
	})
	id := r.runPlacement(nil)
	ll.gate = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	raw, _ := json.Marshal(map[string]any{"grace_s": 120})
	req := httptest.NewRequest("POST", "/v1/placements/"+id+"/stop", bytes.NewReader(raw)).WithContext(ctx)
	req.RemoteAddr = addrNode1
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	if w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	cancel() // the request is over
	start := time.Now()
	close(ll.gate)
	sb := r.waitStop(id)
	if sb.State != model.StopConfirmed || ctxErr != nil {
		t.Fatalf("ladder was cut off with the request: %+v ctxErr=%v", sb, ctxErr)
	}
	if want := start.Add(180 * time.Second); dl.After(want.Add(5*time.Second)) || dl.Before(want.Add(-30*time.Second)) {
		t.Fatalf("ladder deadline %v, want about %v (grace 120 s + 60 s)", dl, want)
	}
}

func TestStopRefusals(t *testing.T) {
	r, ll := stopRig(t, alwaysConfirmed)
	run := r.runPlacement(nil)
	r.pl.deny = func(model.Request) bool { return true }
	_, qd := r.post(withWait(600))
	queued := idOf(qd)
	r.pl.deny = nil

	// QUEUED: 409 naming DELETE
	if c, b := r.stop(addrNode1, queued, nil); c != 409 || !strings.Contains(b["error"].(string), "DELETE") || !strings.Contains(b["error"].(string), "QUEUED") {
		t.Errorf("queued: %d %v", c, b)
	}
	// unknown id
	if c, _ := r.stop(addrNode1, "nope", nil); c != 404 {
		t.Errorf("unknown: %d", c)
	}
	// authz as the cancel: a node that did not place it, a mobile node, an untagged one
	if c, _ := r.stop(addrNode2, run, nil); c != 403 {
		t.Errorf("other agent-host: %d", c)
	}
	if c, _ := r.stop(addrMobile, run, nil); c != 403 {
		t.Errorf("mobile: %d", c)
	}
	if c, _ := r.stop(addrNobody, run, nil); c != 403 {
		t.Errorf("untagged: %d", c)
	}
	if ll.nCalls() != 0 || r.get(run).Stop != nil {
		t.Fatal("a refused stop reached the host or the row")
	}
	// the svc node may stop a placement it did not place
	if c, b := r.stop(addrSvc, run, nil); c != 202 {
		t.Fatalf("svc: %d %v", c, b)
	}
	r.waitStop(run)
	// terminal: 409 naming the state, nothing recorded
	if c, b := r.stop(addrNode1, run, nil); c != 409 || !strings.Contains(b["error"].(string), "CANCELLED") {
		t.Errorf("terminal: %d %v", c, b)
	}
	fin := r.runPlacement(nil)
	r.free(fin)
	if c, b := r.stop(addrNode1, fin, nil); c != 409 || !strings.Contains(b["error"].(string), "EXITED") || r.get(fin).Stop != nil {
		t.Errorf("exited: %d %v", c, b)
	}
}

// START_UNKNOWN and LAUNCHING hold a seat and may be stopped; RESERVED may not.
func TestStopStartUnknownAndLaunchingAllowed(t *testing.T) {
	r, _ := stopRig(t, alwaysConfirmed)
	for _, st := range []string{model.PlStartUnknown, model.PlLaunching} {
		id := r.runPlacement(nil)
		if _, err := r.st.DB().Exec(`UPDATE fleet_placements SET state=? WHERE placement_id=?`, st, id); err != nil {
			t.Fatal(err)
		}
		if c, b := r.stop(addrNode1, id, nil); c != 202 {
			t.Fatalf("%s: %d %v", st, c, b)
		}
		r.waitStop(id)
		if p := r.get(id); p.State != model.PlCancelled {
			t.Fatalf("%s settled to %s", st, p.State)
		}
	}
	id := r.runPlacement(nil)
	if _, err := r.st.DB().Exec(`UPDATE fleet_placements SET state='RESERVED' WHERE placement_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if c, b := r.stop(addrNode1, id, nil); c != 409 {
		t.Fatalf("reserved: %d %v", c, b)
	}
}

func TestStopBodyValidation(t *testing.T) {
	r, ll := stopRig(t, alwaysConfirmed)
	id := r.runPlacement(nil)
	for _, body := range []any{
		map[string]any{"grace_s": 4},
		map[string]any{"grace_s": 601},
		map[string]any{"grace_s": 0},
		map[string]any{"grace_s": -5},
		map[string]any{"grace_s": 5000},
		map[string]any{"grace_s": "soon"},
		map[string]any{"bogus": 1},
		map[string]any{"reason": strings.Repeat("x", 201)},
		map[string]any{"reason": "a\nb"},
	} {
		if c, b := r.stop(addrNode1, id, body); c != 400 {
			t.Errorf("%v: %d %v", body, c, b)
		}
	}
	if ll.nCalls() != 0 || r.get(id).Stop != nil {
		t.Fatal("a rejected body started a stop")
	}
	// the bounds are inclusive; an empty body and {} take the 60 s default
	for i, body := range []any{map[string]any{"grace_s": 5}, nil, map[string]any{}, map[string]any{"grace_s": 600, "reason": strings.Repeat("é", 200)}} {
		id := r.runPlacement(nil)
		if c, b := r.stop(addrNode1, id, body); c != 202 {
			t.Fatalf("%v: %d %v", body, c, b)
		}
		r.waitStop(id)
		want := []time.Duration{5 * time.Second, 60 * time.Second, 60 * time.Second, 600 * time.Second}[i]
		if got := ll.calls[len(ll.calls)-1].Grace; got != want {
			t.Errorf("%v: grace %v, want %v", body, got, want)
		}
	}
}

func TestStopFlagOffAndCapabilities(t *testing.T) {
	r, _ := stopRig(t, alwaysConfirmed)
	id := r.runPlacement(nil)
	r.srv.Flag = func() bool { return false }
	if c, b := r.stop(addrNode1, id, nil); c != 503 {
		t.Fatalf("flag off: %d %v", c, b)
	}
	if r.get(id).Stop != nil {
		t.Fatal("recorded with the flag off")
	}
	r.srv.Flag = func() bool { return true }
	// a launcher that cannot run the ladder: 501 and nothing recorded
	r.srv.Launcher = r.l
	if c, b := r.stop(addrNode1, id, nil); c != 501 {
		t.Fatalf("plain launcher: %d %v", c, b)
	}
	if r.get(id).Stop != nil {
		t.Fatal("recorded without a launcher")
	}
	// a store that cannot hold a stop block: 501
	rf := newRig(t, &qLauncher{})
	if w := rf.do("POST", "/v1/placements/abc/stop", addrNode1, nil); w.Code != 501 {
		t.Fatalf("plain store: %d %s", w.Code, w.Body.String())
	}
}

// exitCodeErr is a real *exec.ExitError, wrapped as ExecInputRunner wraps it.
func exitCodeErr(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("no exit error: %v", err)
	}
	return fmt.Errorf("ssh: %w: flag provided but not defined: -ladder", err)
}

type seqRunner struct {
	mu    sync.Mutex
	outs  []string
	errs  []error
	calls [][]string
}

func (s *seqRunner) RunInput(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := len(s.calls)
	s.calls = append(s.calls, append([]string{name}, args...))
	if i >= len(s.outs) {
		return nil, errors.New("unscripted")
	}
	return []byte(s.outs[i]), s.errs[i]
}

// sshWithLaunch serves Launch from the queue rig fake (the placement is already
// running) and Stop/StopLadder from the real SSH launcher.
type sshWithLaunch struct {
	*launch.SSH
	q *qLauncher
}

func (s *sshWithLaunch) Launch(ctx context.Context, h model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	return s.q.Launch(ctx, h, spec)
}

// Against a v1 host agent (it refuses --ladder with exit 2) the real SSH
// launcher falls back to the plain stop and confirms by a read of the units:
// the slice gone settles; a scope still listed does not.
func TestStopV1Fallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		units     string
		wantStop  string
		wantState string
		seats     int
	}{
		{"absent", `[]`, model.StopConfirmed, model.PlCancelled, 2},
		{"still listed", `[{"unit":"agent-PID.scope","kind":"agent","placement_id":"PID","active":true,"pids":1}]`, model.StopUnknown, model.PlRunning, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newQRig(t)
			r.host("node-1", 2)
			id := r.runPlacement(nil)
			run := &seqRunner{
				outs: []string{"", `{"schema":"fleet.stop.v1","stopped":true}`, strings.ReplaceAll(tc.units, "PID", id)},
				errs: []error{exitCodeErr(t, 2), nil, nil},
			}
			r.srv.Launcher = &sshWithLaunch{SSH: &launch.SSH{Runner: run}, q: r.l}
			t.Cleanup(r.srv.WaitStops)
			if c, b := r.stop(addrNode1, id, nil); c != 202 {
				t.Fatalf("%d %v", c, b)
			}
			sb := r.waitStop(id)
			if sb.State != tc.wantStop || sb.Mode != model.StopModeV1Fallback {
				t.Fatalf("block %+v", sb)
			}
			if tc.wantStop == model.StopConfirmed && sb.Steps[len(sb.Steps)-1].Detail != "v1-fallback" {
				t.Fatalf("detail %q", sb.Steps[len(sb.Steps)-1].Detail)
			}
			if p := r.get(id); p.State != tc.wantState || r.seatsFree("node-1") != tc.seats {
				t.Fatalf("state %s seats %d", p.State, r.seatsFree("node-1"))
			}
			if len(run.calls) != 3 || run.calls[2][len(run.calls[2])-1] != "units" {
				t.Fatalf("calls %v", run.calls)
			}
		})
	}
}
