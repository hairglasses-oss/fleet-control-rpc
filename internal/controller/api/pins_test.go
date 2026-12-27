package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// ?state=CANCELLED is a known state: 200, and the store receives exactly
// ["CANCELLED"] (a lower-case or mixed-case query is upper-cased first).
func TestPlacementsStateCancelledAccepted(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	for i, st := range []string{model.PlCancelled, model.PlRunning} {
		id := string(rune('a'+i)) + "id"
		r.store.placements[id] = &model.Placement{PlacementID: id, Kind: "job", State: st, CreatedAt: t0}
		r.store.order = append(r.store.order, id)
	}
	w := r.do("GET", "/v1/placements?state=CANCELLED", addrNode2, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	if want := [][]string{{"CANCELLED"}}; !reflect.DeepEqual(r.store.placementStates, want) {
		t.Fatalf("store received states %q, want %q", r.store.placementStates, want)
	}
	ps := decode(t, w)["placements"].([]any)
	if len(ps) != 1 || ps[0].(map[string]any)["state"] != "CANCELLED" {
		t.Errorf("placements = %v", ps)
	}
	// Lower case is normalised before the store sees it.
	r.store.placementStates = nil
	if w := r.do("GET", "/v1/placements?state=cancelled", addrNode2, nil); w.Code != http.StatusOK ||
		!reflect.DeepEqual(r.store.placementStates, [][]string{{"CANCELLED"}}) {
		t.Errorf("lower-case: %d %q", w.Code, r.store.placementStates)
	}
}

// A placer that names a host missing from the snapshots must not reach
// Acquire or the launcher: 409, the placement is released as failed.
func TestRunChosenHostNotInSnapshot(t *testing.T) {
	l := &fakeLauncher{}
	r := rigWithHost(t, l, chosen("ghost")) // snapshots only hold node-2
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	id := onlyID(t, r)
	body := decode(t, w)
	if body["state"] != "FAILED" || body["reason"] != "chosen host is not in the snapshot" {
		t.Errorf("body %v", body)
	}
	if !reflect.DeepEqual(r.store.releases, []releaseCall{{id, "failed"}}) {
		t.Errorf("releases %v", r.store.releases)
	}
	if len(r.store.acquires) != 0 || len(l.specs) != 0 {
		t.Errorf("acquire %v or launch %d ran for an unknown host", r.store.acquires, len(l.specs))
	}
	if r.store.placements[id].State != model.PlFailed {
		t.Errorf("stored state %s", r.store.placements[id].State)
	}
	if len(r.evidence) != 1 || r.evidence[0].State != model.PlFailed {
		t.Errorf("evidence %+v", r.evidence)
	}
}

// A launcher reply of state "unknown" with a nil error is recorded as
// START_UNKNOWN together with that reply, not with a nil launch result.
func TestRunUnknownLaunchResultIsRecorded(t *testing.T) {
	res := agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: "agent-x.scope", State: "unknown", Reason: "systemctl show: bus", Pids: []int{7}}
	l := &fakeLauncher{res: res}
	r := rigWithHost(t, l, chosen("node-2"))
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != http.StatusAccepted {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	var su *stateCall
	for i := range r.store.states {
		if r.store.states[i].State == model.PlStartUnknown {
			su = &r.store.states[i]
		}
	}
	if su == nil {
		t.Fatalf("no START_UNKNOWN write: %+v", r.store.states)
	}
	if su.Launch == nil || !reflect.DeepEqual(*su.Launch, res) {
		t.Fatalf("START_UNKNOWN launch result = %+v, want %+v", su.Launch, res)
	}
	if len(r.store.releases) != 0 {
		t.Errorf("an unknown launch released the seat: %v", r.store.releases)
	}
	// The transport-error path is the contrast: no result is known there.
	l2 := &fakeLauncher{err: context.DeadlineExceeded}
	r2 := rigWithHost(t, l2, chosen("node-2"))
	r2.do("POST", "/v1/run", addrNode1, runReq(nil))
	for _, s := range r2.store.states {
		if s.State == model.PlStartUnknown && s.Launch != nil {
			t.Errorf("transport-error START_UNKNOWN carries a result: %+v", s.Launch)
		}
	}
}

// A dry run answering "refused" is a failure even when it also carries argv:
// the state alone decides, argv only matters for the non-refused states.
func TestRunDryRunRefusedWithArgvIsFailed(t *testing.T) {
	argv := []string{"systemd-run", "--user", "--scope", "--", "tmux"}
	d := &dryLauncher{dryRes: agent.LaunchResult{State: "refused", Reason: "cwd outside /data", Argv: argv}}
	r := rigWithHost(t, d, chosen("node-2"))
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	id := onlyID(t, r)
	body := decode(t, w)
	if body["state"] != "FAILED" || body["reason"] != "cwd outside /data" {
		t.Errorf("body %v", body)
	}
	if !reflect.DeepEqual(r.store.releases, []releaseCall{{id, "failed"}}) {
		t.Errorf("releases %v", r.store.releases)
	}
	if r.store.placements[id].State != model.PlFailed {
		t.Errorf("stored state %s", r.store.placements[id].State)
	}
}

// ctxStore fails every call made with a cancelled context and counts them, so
// it detects a handler that passes the request context (instead of
// context.WithoutCancel) to the store or launcher.
type ctxStore struct {
	*fakeStore
	cancelledCalls []string
}

func (c *ctxStore) seen(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		c.cancelledCalls = append(c.cancelledCalls, op)
		return err
	}
	return nil
}

func (c *ctxStore) Snapshots(ctx context.Context) ([]model.HostSnapshot, error) {
	if err := c.seen(ctx, "Snapshots"); err != nil {
		return nil, err
	}
	return c.fakeStore.Snapshots(ctx)
}

func (c *ctxStore) CreatePlacement(ctx context.Context, p model.Placement) error {
	if err := c.seen(ctx, "CreatePlacement"); err != nil {
		return err
	}
	return c.fakeStore.CreatePlacement(ctx, p)
}

func (c *ctxStore) Acquire(ctx context.Context, hid, id, holder, unit string, now time.Time) (model.Lease, error) {
	if err := c.seen(ctx, "Acquire"); err != nil {
		return model.Lease{}, err
	}
	return c.fakeStore.Acquire(ctx, hid, id, holder, unit, now)
}

func (c *ctxStore) SetPlacementState(ctx context.Context, id, state string, now time.Time, l *agent.LaunchResult) error {
	if err := c.seen(ctx, "SetPlacementState:"+state); err != nil {
		return err
	}
	return c.fakeStore.SetPlacementState(ctx, id, state, now, l)
}

func (c *ctxStore) Release(ctx context.Context, id, reason string, code *int, now time.Time) error {
	if err := c.seen(ctx, "Release:"+reason); err != nil {
		return err
	}
	return c.fakeStore.Release(ctx, id, reason, code, now)
}

func (c *ctxStore) Placement(ctx context.Context, id string) (model.Placement, error) {
	if err := c.seen(ctx, "Placement"); err != nil {
		return model.Placement{}, err
	}
	return c.fakeStore.Placement(ctx, id)
}

// ctxLauncher fails a Launch made with a cancelled context.
type ctxLauncher struct {
	fakeLauncher
	cancelled int
}

func (l *ctxLauncher) Launch(ctx context.Context, h model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	if err := ctx.Err(); err != nil {
		l.cancelled++
		return agent.LaunchResult{}, err
	}
	return l.fakeLauncher.Launch(ctx, h, spec)
}

// TestRunClientGoneStillRecordsOutcome pins context.WithoutCancel in handleRun:
// the request context is already cancelled (the client went away), yet the
// placement is still created, launched and recorded RUNNING, and the seat is
// not released.
func TestRunClientGoneStillRecordsOutcome(t *testing.T) {
	started := time.Date(2026, 11, 8, 1, 30, 2, 0, time.UTC)
	l := &ctxLauncher{fakeLauncher: fakeLauncher{res: agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: "x.scope", State: "started", StartedAt: started}}}
	r := rigWithHost(t, l, chosen("node-2"))
	cs := &ctxStore{fakeStore: r.store}
	r.srv.Store = cs
	r.srv.Launcher = l
	r.h = r.srv.Handler()

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw := `{"schema":"` + model.SchemaRun + `","kind":"agent","cmd":["claude"],"holder":"node-1/api-worker"}`
	req := httptest.NewRequest("POST", "/v1/run", strings.NewReader(raw)).WithContext(cctx)
	req.RemoteAddr = addrNode1
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)

	if len(cs.cancelledCalls) != 0 || l.cancelled != 0 {
		t.Fatalf("handler used the cancelled request context: store %v, launcher %d", cs.cancelledCalls, l.cancelled)
	}
	if w.Code != http.StatusCreated {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	id := onlyID(t, r)
	if got := r.store.placements[id].State; got != model.PlRunning {
		t.Errorf("stored state %s, want RUNNING", got)
	}
	var running bool
	for _, s := range r.store.states {
		running = running || s.State == model.PlRunning
	}
	if !running {
		t.Errorf("no RUNNING write: %+v", r.store.states)
	}
	if len(r.store.releases) != 0 {
		t.Errorf("seat released after the client left: %v", r.store.releases)
	}
	if len(l.specs) != 1 {
		t.Errorf("launches = %d, want 1", len(l.specs))
	}
}
