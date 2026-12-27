package tick

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// fakeStore implements only Expire and MarkOffline; the embedded nil
// interface panics on anything else.
type fakeStore struct {
	model.Store
	mu        sync.Mutex
	events    []string
	times     []time.Time
	expired   []model.Lease
	offline   []string
	expireErr error
	offErr    error
	calls     chan struct{}
}

func (f *fakeStore) Expire(_ context.Context, now time.Time) ([]model.Lease, error) {
	f.mu.Lock()
	f.events = append(f.events, "expire")
	f.times = append(f.times, now)
	f.mu.Unlock()
	return f.expired, f.expireErr
}

func (f *fakeStore) MarkOffline(_ context.Context, now time.Time) ([]string, error) {
	f.mu.Lock()
	f.events = append(f.events, "offline")
	f.times = append(f.times, now)
	f.mu.Unlock()
	if f.calls != nil {
		select {
		case f.calls <- struct{}{}:
		default:
		}
	}
	return f.offline, f.offErr
}

func TestOnce(t *testing.T) {
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	lease := model.Lease{Hid: "node-1", SlotIndex: 2, PlacementID: "p1"}
	errA, errB := errors.New("expire boom"), errors.New("offline boom")
	tests := []struct {
		name        string
		st          *fakeStore
		wantErr     error
		wantExpired int
		wantOffline []string
	}{
		{"nothing to do", &fakeStore{}, nil, 0, nil},
		{"both fire", &fakeStore{expired: []model.Lease{lease}, offline: []string{"node-3", "node-4"}}, nil, 1, []string{"node-3", "node-4"}},
		{"expire error first, offline still runs", &fakeStore{expireErr: errA, offErr: errB, offline: []string{"x"}}, errA, 0, nil},
		{"offline error only", &fakeStore{expired: []model.Lease{lease}, offErr: errB}, errB, 1, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := tc.st
			var gotExpired []model.Lease
			var gotOffline []string
			var logs int
			tk := &Ticker{
				Store:     st,
				Now:       func() time.Time { return now },
				Logf:      func(string, ...any) { logs++ },
				OnExpired: func(l []model.Lease) { gotExpired = l },
				OnOffline: func(h []string) { gotOffline = h },
			}
			err := tk.Once(context.Background())
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
			if want := []string{"expire", "offline"}; !reflect.DeepEqual(st.events, want) {
				t.Errorf("order = %v, want %v", st.events, want)
			}
			for i, got := range st.times {
				if !got.Equal(now) {
					t.Errorf("call %d now = %v, want injected %v", i, got, now)
				}
			}
			if len(gotExpired) != tc.wantExpired {
				t.Errorf("OnExpired got %d leases, want %d", len(gotExpired), tc.wantExpired)
			}
			if !reflect.DeepEqual(gotOffline, tc.wantOffline) {
				t.Errorf("OnOffline got %v, want %v", gotOffline, tc.wantOffline)
			}
			if logs == 0 && (tc.wantErr != nil || tc.wantExpired > 0 || len(tc.wantOffline) > 0) {
				t.Error("nothing logged")
			}
		})
	}
}

func TestOnceNilHooksAndLogf(t *testing.T) {
	st := &fakeStore{expired: []model.Lease{{Hid: "a"}}, offline: []string{"a"}}
	tk := &Ticker{Store: st, Now: func() time.Time { return time.Unix(0, 0) }}
	if err := tk.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	st := &fakeStore{calls: make(chan struct{}, 8)}
	tk := &Ticker{Store: st, Now: func() time.Time { return time.Unix(0, 0) }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tk.Run(ctx, time.Millisecond); close(done) }()
	select {
	case <-st.calls:
	case <-time.After(5 * time.Second):
		t.Fatal("Run never ticked")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}

func TestRunCancelledContextReturnsWithoutTicking(t *testing.T) {
	st := &fakeStore{}
	tk := &Ticker{Store: st, Now: func() time.Time { return time.Unix(0, 0) }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { tk.Run(ctx, time.Hour); close(done) }()
	select {
	case <-done:
	case <-time.After(50 * time.Millisecond):
		t.Fatal("Run with a cancelled context did not return")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.events) != 0 {
		t.Errorf("ticked %v on a cancelled context", st.events)
	}
}

func TestRunErrorsNotFatal(t *testing.T) {
	st := &fakeStore{expireErr: errors.New("boom"), calls: make(chan struct{}, 8)}
	var mu sync.Mutex
	var logged int
	tk := &Ticker{
		Store: st, Now: func() time.Time { return time.Unix(0, 0) },
		Logf: func(string, ...any) { mu.Lock(); logged++; mu.Unlock() },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tk.Run(ctx, time.Millisecond); close(done) }()
	for i := 0; i < 2; i++ { // survives more than one failing tick
		select {
		case <-st.calls:
		case <-time.After(5 * time.Second):
			t.Fatal("Run stopped ticking after an error")
		}
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if logged == 0 {
		t.Error("errors not logged")
	}
}
