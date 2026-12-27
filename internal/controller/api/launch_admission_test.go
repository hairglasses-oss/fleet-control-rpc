package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Advancing an injected clock after the reservation models a paused handler
// without sleeps or a concurrent expiry sweep.
type delayedAcquireStore struct {
	model.Store
	afterAcquire func()
}

func (s delayedAcquireStore) Acquire(ctx context.Context, hid, id, holder, unit string, now time.Time) (model.Lease, error) {
	l, err := s.Store.Acquire(ctx, hid, id, holder, unit, now)
	if err == nil {
		s.afterAcquire()
	}
	return l, err
}

func TestRunRechecksLaunchAdmissionTime(t *testing.T) {
	for _, delay := range []time.Duration{time.Second, model.LeaseTTL + time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			launcher := &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}}
			r, st := realStoreRig(t, launcher)
			now := t0
			r.srv.Now = func() time.Time { return now }
			r.srv.Store = delayedAcquireStore{Store: st, afterAcquire: func() { now = now.Add(delay) }}
			w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
			placements, err := st.Placements(context.Background(), nil, 10)
			if err != nil || len(placements) != 1 {
				t.Fatalf("placements=%+v err=%v", placements, err)
			}
			if delay < model.LeaseTTL {
				if w.Code != http.StatusCreated || len(launcher.specs) != 1 || placements[0].State != model.PlRunning {
					t.Fatalf("valid control failed: code=%d dispatches=%d state=%s body=%s", w.Code, len(launcher.specs), placements[0].State, w.Body.String())
				}
			} else if w.Code != http.StatusInternalServerError || len(launcher.specs) != 0 || placements[0].State != model.PlFailed {
				t.Fatalf("expired launch dispatched: code=%d dispatches=%d state=%s body=%s", w.Code, len(launcher.specs), placements[0].State, w.Body.String())
			}
		})
	}
}
