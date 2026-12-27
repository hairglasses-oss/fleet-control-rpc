// Package tick runs the controller's housekeeping: expire leases past their
// TTL and mark hosts offline when their heartbeat stopped.
package tick

import (
	"context"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Ticker drives Store.Expire and Store.MarkOffline. Now is injected; Logf,
// OnExpired, OnOffline and OnTick are optional.
type Ticker struct {
	Store     model.Store
	Now       func() time.Time
	Logf      func(string, ...any)
	OnExpired func([]model.Lease)
	OnOffline func([]string)
	// OnTick runs at the end of every Once, after Expire and MarkOffline and
	// whether or not either failed. It is where the drain notifier hooks in. A
	// slow OnTick delays the next Once, so a hook that can block starts its own
	// goroutine.
	OnTick func(ctx context.Context)
}

func (t *Ticker) logf(format string, args ...any) {
	if t.Logf != nil {
		t.Logf(format, args...)
	}
}

// Once runs Expire then MarkOffline at one instant. Both always run; the
// first error is returned.
func (t *Ticker) Once(ctx context.Context) error {
	now := t.Now()
	var first error

	expired, err := t.Store.Expire(ctx, now)
	if err != nil {
		t.logf("tick: expire: %v", err)
		first = err
	} else if len(expired) > 0 {
		t.logf("tick: expired %d lease(s)", len(expired))
		if t.OnExpired != nil {
			t.OnExpired(expired)
		}
	}

	offline, err := t.Store.MarkOffline(ctx, now)
	if err != nil {
		t.logf("tick: mark offline: %v", err)
		if first == nil {
			first = err
		}
	} else if len(offline) > 0 {
		t.logf("tick: %d host(s) marked offline", len(offline))
		if t.OnOffline != nil {
			t.OnOffline(offline)
		}
	}

	if t.OnTick != nil {
		t.OnTick(ctx)
	}
	return first
}

// Run calls Once every interval until ctx is done. Errors are logged, never
// fatal.
func (t *Ticker) Run(ctx context.Context, every time.Duration) {
	tk := time.NewTicker(every)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			if err := t.Once(ctx); err != nil {
				t.logf("tick: %v", err)
			}
		}
	}
}
