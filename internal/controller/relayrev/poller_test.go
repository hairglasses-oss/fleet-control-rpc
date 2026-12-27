package relayrev

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type snapStore struct {
	model.Store
	mu    sync.Mutex
	snaps []model.HostSnapshot
}

func (s *snapStore) Snapshots(context.Context) ([]model.HostSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.HostSnapshot(nil), s.snaps...), nil
}

func host(hid, tag, dns string) model.HostSnapshot {
	return model.HostSnapshot{Host: model.Host{Hid: hid, Tag: tag, MagicDNS: dns}}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var t0 = time.Date(2026, 11, 10, 19, 41, 0, 0, time.UTC)

const okBody = "fleet_mesh_build_info{revision=\"12345678\",modified=\"false\"} 1\n"

// serverFetch sends every fetch to srv regardless of the host in the URL, and
// records the requested paths.
func serverFetch(srv *httptest.Server, hits *atomic.Int32) Fetch {
	inner := HTTPFetch(srv.Client())
	return func(ctx context.Context, raw string) (int, []byte, error) {
		hits.Add(1)
		u, _ := url.Parse(raw)
		return inner(ctx, srv.URL+u.Path)
	}
}

func newPoller(st model.Store, f Fetch, c *clock) *Poller {
	return &Poller{Store: st, Fetch: f, Now: c.now, Timeout: 200 * time.Millisecond}
}

func TestPollerOKAndEligibility(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(okBody))
	}))
	defer srv.Close()
	var hits atomic.Int32
	c := &clock{t: t0}
	st := &snapStore{snaps: []model.HostSnapshot{
		host("node-1", model.TagAgentHost, "node-1.example.invalid"),
		host("lap", model.TagMobile, "lap.example.invalid"),
		host("exc", model.TagAgentHost, "exc.example.invalid"),
	}}
	p := newPoller(st, serverFetch(srv, &hits), c)
	p.Exclude = func(h model.Host) (string, bool) { return "x", h.Hid == "exc" }
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	o, ok := p.Observation("node-1")
	if !ok || o.Revision != "12345678" || o.Modified || o.Error != "" || !o.ObservedAt.Equal(t0) {
		t.Fatalf("node-1 = %+v ok=%v", o, ok)
	}
	for _, hid := range []string{"lap", "exc"} {
		if _, ok := p.Observation(hid); ok {
			t.Fatalf("%s was polled", hid)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
}

func TestPollerRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(okBody)) }))
	defer srv.Close()
	var hits atomic.Int32
	c := &clock{t: t0}
	st := &snapStore{snaps: []model.HostSnapshot{host("node-1", model.TagAgentHost, "a")}}
	p := newPoller(st, serverFetch(srv, &hits), c)
	poll := func() {
		t.Helper()
		if err := p.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	c.add(10 * time.Second)
	poll()
	c.add(4 * time.Minute)
	poll() // 4m10s after the first: still inside 5 min
	if hits.Load() != 1 {
		t.Fatalf("hits = %d after 4m10s, want 1", hits.Load())
	}
	c.add(50 * time.Second)
	poll() // 5m00s
	if hits.Load() != 2 {
		t.Fatalf("hits = %d after 5m, want 2", hits.Load())
	}
}

func TestPollerErrorKeepsLastRevision(t *testing.T) {
	var mode atomic.Value
	mode.Store("ok")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode.Load().(string) {
		case "ok":
			_, _ = w.Write([]byte(okBody))
		case "500":
			w.WriteHeader(500)
		case "garbage":
			_, _ = w.Write([]byte("hello"))
		}
	}))
	defer srv.Close()
	var hits atomic.Int32
	c := &clock{t: t0}
	st := &snapStore{snaps: []model.HostSnapshot{host("node-1", model.TagAgentHost, "a")}}
	p := newPoller(st, serverFetch(srv, &hits), c)
	step := func(m, wantErr string) Observation {
		t.Helper()
		mode.Store(m)
		c.add(DefaultInterval)
		if err := p.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		o, _ := p.Observation("node-1")
		if o.Error != wantErr {
			t.Fatalf("mode %s: error = %q, want %q", m, o.Error, wantErr)
		}
		return o
	}
	first := step("ok", "")
	o := step("500", "http_500")
	if o.Revision != "12345678" || !o.ObservedAt.Equal(first.ObservedAt) {
		t.Fatalf("revision/observed_at not kept: %+v vs %+v", o, first)
	}
	o = step("garbage", ReasonNoBuild)
	if o.Revision != "12345678" {
		t.Fatalf("revision lost: %+v", o)
	}
	o = step("ok", "")
	if o.Error != "" || !o.ObservedAt.After(first.ObservedAt) {
		t.Fatalf("recovery: %+v", o)
	}
}

func TestPollerFirstFailureHasNoRevision(t *testing.T) {
	c := &clock{t: t0}
	st := &snapStore{snaps: []model.HostSnapshot{host("node-1", model.TagAgentHost, "a"), host("node-2", model.TagAgentHost, "")}}
	p := newPoller(st, func(context.Context, string) (int, []byte, error) {
		return 0, nil, errors.New("dial tcp 198.51.100.9:7420: connect: connection refused")
	}, c)
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	o, ok := p.Observation("node-1")
	if !ok || o.Revision != "" || o.Error != ReasonUnreachable || !o.ObservedAt.Equal(t0) {
		t.Fatalf("node-1 = %+v", o)
	}
	if strings.Contains(o.Error, "100.64") {
		t.Fatal("host text leaked into the reason")
	}
	o, _ = p.Observation("node-2")
	if o.Error != ReasonNoAddress {
		t.Fatalf("node-2 = %+v", o)
	}
}

func TestPollerTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	var hits atomic.Int32
	c := &clock{t: t0}
	st := &snapStore{snaps: []model.HostSnapshot{host("node-1", model.TagAgentHost, "a")}}
	p := newPoller(st, serverFetch(srv, &hits), c)
	p.Timeout = 50 * time.Millisecond
	start := time.Now()
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("poll took %v", d)
	}
	if o, _ := p.Observation("node-1"); o.Error != ReasonTimeout {
		t.Fatalf("node-1 = %+v", o)
	}
}

func TestPollerBoundedConcurrencyAndForget(t *testing.T) {
	var cur, peak atomic.Int32
	f := func(ctx context.Context, _ string) (int, []byte, error) {
		n := cur.Add(1)
		for {
			pk := peak.Load()
			if n <= pk || peak.CompareAndSwap(pk, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		cur.Add(-1)
		return 200, []byte(okBody), nil
	}
	c := &clock{t: t0}
	st := &snapStore{}
	for _, h := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		st.snaps = append(st.snaps, host(h, model.TagAgentHost, h))
	}
	p := newPoller(st, f, c)
	p.MaxConc = 2
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if peak.Load() > 2 || peak.Load() < 1 {
		t.Fatalf("peak concurrency %d, want <=2", peak.Load())
	}
	for _, h := range "abcdefgh" {
		if _, ok := p.Observation(string(h)); !ok {
			t.Fatalf("%c not observed", h)
		}
	}
	st.mu.Lock()
	st.snaps = st.snaps[:1]
	st.mu.Unlock()
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Observation("h"); ok {
		t.Fatal("departed host not forgotten")
	}
}

func TestPollerEnrolledMatchesRegistryAliases(t *testing.T) {
	p := &Poller{
		Enrolled: ParseEnrolled("node-1,node-2,node-5"),
		Aliases: map[string][]string{
			"studio-host-5": {"node-5", "workstation-alpha"},
		},
	}
	node5 := model.Host{Hid: "studio-host-5", RegistryName: "studio-host-5", SSHAlias: "studio-host-5", Tag: model.TagAgentHost}
	node6 := model.Host{Hid: "studio-host-6", RegistryName: "studio-host-6", SSHAlias: "studio-host-6", Tag: model.TagAgentHost}
	if !p.Applicable(node5) {
		t.Fatal("expected studio-host-5 to match Enrolled node-5 via Aliases")
	}
	if p.Applicable(node6) {
		t.Fatal("expected unenrolled studio-host-6 not to match")
	}
}
