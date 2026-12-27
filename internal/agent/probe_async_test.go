package agent

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// lockedBuf is a log sink the tests may read while Run still writes.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func waitFor(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	end := time.Now().Add(limit)
	for time.Now().Before(end) {
		if ok() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", limit, what)
}

// A Collect that blocks past its deadline must not delay the heartbeats, the
// overrun is counted and logged once, and the last good report is still what
// the heartbeat serves.
func TestProbeOverrunDoesNotDelayHeartbeat(t *testing.T) {
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	var log lockedBuf
	a.Log = &log
	var calls atomic.Int32
	release := make(chan struct{})
	a.Probe = func(ctx context.Context) probe.Report {
		if calls.Add(1) == 1 {
			return sampleReport() // the good report
		}
		select { // the second Collect hangs and ignores nothing but its deadline
		case <-ctx.Done():
		case <-release:
		}
		return probe.Report{Seats: probe.Seats{Count: 99, State: probe.StateObserved}}
	}
	a.ProbeDeadline = 30 * time.Millisecond
	a.ProbeEvery = 10 * time.Millisecond
	a.HeartbeatEvery = 5 * time.Millisecond
	a.ServicesEvery = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(cancel)

	waitFor(t, "an overrun", 2*time.Second, func() bool { o, _ := a.ProbeStats(); return o >= 1 })
	// Heartbeats keep landing while a Collect is stuck: read heartbeat.json's
	// tick count from the log across a window longer than the deadline.
	before := strings.Count(log.String(), "tick heartbeat")
	time.Sleep(100 * time.Millisecond)
	after := strings.Count(log.String(), "tick heartbeat")
	if after-before < 5 {
		t.Fatalf("heartbeats stalled while the probe was stuck: %d then %d ticks", before, after)
	}
	hb := readHeartbeat(t, a)
	if hb.Seats.Count != 3 || hb.Seats.State != probe.StateObserved {
		t.Fatalf("last good report not served: %+v", hb.Seats)
	}
	cancel()
	<-done
	o, _ := a.ProbeStats()
	if got := strings.Count(log.String(), "overran"); got != int(o) {
		t.Fatalf("overrun must be logged once per occurrence: %d lines for %d overruns, log:\n%s", got, o, log.String())
	}
}

// A Collect that ignores its context entirely is still counted at the deadline,
// no second Collect starts while it runs, and the skipped ticks are counted.
func TestProbeNoSecondCollectWhileOneRuns(t *testing.T) {
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	var log lockedBuf
	a.Log = &log
	var started, concurrent, maxConcurrent atomic.Int32
	release := make(chan struct{})
	a.Probe = func(ctx context.Context) probe.Report {
		started.Add(1)
		c := concurrent.Add(1)
		for {
			m := maxConcurrent.Load()
			if c <= m || maxConcurrent.CompareAndSwap(m, c) {
				break
			}
		}
		defer concurrent.Add(-1)
		<-release // ignores ctx
		return sampleReport()
	}
	a.ProbeDeadline = 20 * time.Millisecond
	a.ProbeEvery = 5 * time.Millisecond
	a.HeartbeatEvery = time.Hour
	a.ServicesEvery = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	waitFor(t, "skipped ticks and an overrun", 2*time.Second, func() bool {
		o, s := a.ProbeStats()
		return o >= 1 && s >= 3
	})
	if n := started.Load(); n != 1 {
		t.Fatalf("a second Collect started while the first was in flight: %d started", n)
	}
	close(release)
	waitFor(t, "the next Collect after the first returned", 2*time.Second, func() bool { return started.Load() >= 2 })
	cancel()
	<-done
	if m := maxConcurrent.Load(); m != 1 {
		t.Fatalf("max concurrent Collects %d, want 1", m)
	}
	if !strings.Contains(log.String(), "skipped: previous collect still running") {
		t.Fatalf("skip not logged:\n%s", log.String())
	}
}

// TickProbe discards the report of an overrunning Collect and keeps the prior one.
func TestTickProbeOverrunKeepsLastGood(t *testing.T) {
	a := newAgent(t, &FakeRunner{}, sampleReport())
	if _, err := a.TickProbe(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.ProbeDeadline = 10 * time.Millisecond
	a.Probe = func(ctx context.Context) probe.Report {
		<-ctx.Done()
		return probe.Report{Seats: probe.Seats{Count: 99, State: probe.StateObserved}}
	}
	if _, err := a.TickProbe(context.Background()); !errors.Is(err, errProbeOverrun) {
		t.Fatalf("want overrun error, got %v", err)
	}
	if o, _ := a.ProbeStats(); o != 1 {
		t.Fatalf("overruns %d, want 1", o)
	}
	a.mu.Lock()
	got := a.last.Seats.Count
	a.mu.Unlock()
	if got != 3 {
		t.Fatalf("last good report replaced by the overrun one: seats %d", got)
	}
	// A shutdown mid-Collect is not an overrun.
	ctx, cancel := context.WithCancel(context.Background())
	a.Probe = func(c context.Context) probe.Report { cancel(); <-c.Done(); return sampleReport() }
	if _, err := a.TickProbe(ctx); errors.Is(err, errProbeOverrun) {
		t.Fatalf("a cancelled parent was counted as an overrun")
	}
	if o, _ := a.ProbeStats(); o != 1 {
		t.Fatalf("overruns %d after shutdown, want 1", o)
	}
}

// The probe never blocks the first heartbeat, and the first good probe
// triggers one early heartbeat that carries the seat count.
func TestRunFirstHeartbeatDoesNotWaitForProbe(t *testing.T) {
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	var log lockedBuf
	a.Log = &log
	release := make(chan struct{})
	a.Probe = func(ctx context.Context) probe.Report {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return sampleReport()
	}
	a.ProbeEvery, a.HeartbeatEvery, a.ServicesEvery = time.Hour, time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the first heartbeat while the probe is blocked", time.Second, func() bool {
		return strings.Contains(log.String(), "tick heartbeat") && strings.Contains(log.String(), "tick services")
	})
	if hb := readHeartbeat(t, a); hb.Seats.State != probe.StateUnknown {
		t.Fatalf("heartbeat before any probe must say unknown seats: %+v", hb.Seats)
	}
	close(release)
	waitFor(t, "the early heartbeat after the first probe", time.Second, func() bool {
		return readHeartbeat(t, a).Seats.Count == 3
	})
}
