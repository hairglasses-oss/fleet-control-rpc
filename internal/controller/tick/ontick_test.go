package tick

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

type ctxKey struct{}

func TestOnTickRunsLastWithTheOnceContext(t *testing.T) {
	st := &fakeStore{}
	var order []string
	var gotCtx context.Context
	tk := &Ticker{
		Store: st, Now: func() time.Time { return time.Unix(0, 0) },
		OnTick: func(ctx context.Context) {
			gotCtx = ctx
			st.mu.Lock()
			order = append([]string(nil), st.events...)
			st.mu.Unlock()
			order = append(order, "ontick")
		},
	}
	ctx := context.WithValue(context.Background(), ctxKey{}, "once")
	if err := tk.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"expire", "offline", "ontick"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order %v, want %v", order, want)
	}
	if gotCtx == nil || gotCtx.Value(ctxKey{}) != "once" {
		t.Error("OnTick did not receive the Once context")
	}
}

// A failing Expire or MarkOffline does not skip the hook, and the first error
// is still the one returned.
func TestOnTickRunsAfterStoreErrors(t *testing.T) {
	boom := errors.New("expire boom")
	st := &fakeStore{expireErr: boom, offErr: errors.New("offline boom")}
	calls := 0
	tk := &Ticker{Store: st, Now: func() time.Time { return time.Unix(0, 0) }, OnTick: func(context.Context) { calls++ }}
	if err := tk.Once(context.Background()); !errors.Is(err, boom) {
		t.Errorf("err %v, want the first error", err)
	}
	if calls != 1 {
		t.Errorf("OnTick calls %d, want 1", calls)
	}
}

func TestNilOnTickIsANoOp(t *testing.T) {
	tk := &Ticker{Store: &fakeStore{}, Now: func() time.Time { return time.Unix(0, 0) }}
	if err := tk.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
}
