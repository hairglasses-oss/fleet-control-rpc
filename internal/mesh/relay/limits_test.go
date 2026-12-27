package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

func fakeClock(start time.Time) (func() time.Time, func(time.Duration)) {
	var mu sync.Mutex
	now := start
	return func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
}

// Run with -race: many goroutines rotating sessions across a few nodes. With
// the clock frozen no tokens refill, so each node admits exactly its
// aggregate cap no matter how many distinct from_session values it invents.
func TestLimitsConcurrentRotationHoldsNodeCap(t *testing.T) {
	l := NewLimits(10*time.Second, 5, time.Second) // node cap 10
	now, _ := fakeClock(time.Unix(5000, 0))
	l.now = now
	nodes := []string{"id:1", "id:2", "id:3", "id:4"}
	var admitted [4]atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				ni := (g + i) % len(nodes)
				if l.AllowFrom(nodes[ni], fmt.Sprintf("rot-%d-%d", g, i)) {
					admitted[ni].Add(1)
				}
				if i%50 == 0 {
					l.Prune()
					l.Tracked()
				}
			}
		}(g)
	}
	wg.Wait()
	for i := range nodes {
		if got := admitted[i].Load(); got != 10 {
			t.Errorf("node %s admitted %d, want exactly 10 (aggregate cap)", nodes[i], got)
		}
	}
}

func TestLimitsSessionSubBucketUnderNodeAggregate(t *testing.T) {
	l := NewLimits(10*time.Second, 3, time.Second) // session 3, node 6
	now, _ := fakeClock(time.Unix(1000, 0))
	l.now = now
	for i := 0; i < 3; i++ {
		if !l.AllowFrom("id:7", "s1") {
			t.Fatalf("s1 token %d refused", i)
		}
	}
	if l.AllowFrom("id:7", "s1") {
		t.Fatal("s1 sub-bucket should be exhausted")
	}
	for i := 0; i < 3; i++ {
		if !l.AllowFrom("id:7", "s2") {
			t.Fatalf("s2 token %d refused: sub-buckets must be independent", i)
		}
	}
	if l.AllowFrom("id:7", "s3") {
		t.Fatal("node aggregate (6) must refuse a fresh session")
	}
	if !l.AllowFrom("id:8", "s1") {
		t.Fatal("another node must be unaffected")
	}
}

func TestLimitsEmptyNodeRefused(t *testing.T) {
	l := NewLimits(0, 3, 0)
	for _, n := range []string{"", "  "} {
		if ok, _ := l.Take(n, "s"); ok {
			t.Fatalf("unattributable node %q was admitted", n)
		}
	}
	if NodeKey(0, "") != "" || NodeKey(0, "Node-1") != "name:node-1" || NodeKey(42, "node-1") != "id:42" {
		t.Fatal("NodeKey mapping")
	}
}

func TestLimitsRetryAfterHint(t *testing.T) {
	l := NewLimits(0, 1, 4*time.Second) // node cap 2
	now, _ := fakeClock(time.Unix(1000, 0))
	l.now = now
	if !l.AllowFrom("n", "s") {
		t.Fatal("first refused")
	}
	ok, wait := l.Take("n", "s")
	if ok || wait < 3*time.Second || wait > 4*time.Second {
		t.Fatalf("ok=%v wait=%v, want refusal with ~4s hint", ok, wait)
	}
}

func TestLimitsPruneEvictsIdleBuckets(t *testing.T) {
	l := NewLimits(10*time.Second, 3, time.Second) // full refill of the node bucket: 6 s
	now, advance := fakeClock(time.Unix(1000, 0))
	l.now = now
	for i := 0; i < 50; i++ {
		for j := 0; j < 3; j++ { // drain the session sub-bucket so it is not full after 1 s
			l.AllowFrom(fmt.Sprintf("id:%d", i), "s")
		}
	}
	if n, s := l.Tracked(); n != 50 || s != 50 {
		t.Fatalf("tracked nodes=%d sessions=%d, want 50/50", n, s)
	}
	advance(time.Second) // buckets are not yet back to full: kept
	l.Prune()
	if n, _ := l.Tracked(); n != 50 {
		t.Fatalf("pruned busy nodes: %d left", n)
	}
	advance(l.pruneEvery + 10*time.Second) // all idle past full refill
	l.AllowFrom("id:fresh", "s")           // eviction runs on access
	if n, s := l.Tracked(); n != 1 || s != 1 {
		t.Fatalf("after idle TTL tracked nodes=%d sessions=%d, want 1/1", n, s)
	}
}

func TestLimitsEvictionIsLossless(t *testing.T) {
	l := NewLimits(10*time.Second, 3, time.Second)
	now, advance := fakeClock(time.Unix(1000, 0))
	l.now = now
	for i := 0; i < 3; i++ {
		l.AllowFrom("n", "s")
	}
	if l.AllowFrom("n", "s") {
		t.Fatal("4th allowed")
	}
	advance(time.Hour)
	l.Prune()
	if n, _ := l.Tracked(); n != 0 {
		t.Fatalf("idle node kept: %d", n)
	}
	for i := 0; i < 3; i++ {
		if !l.AllowFrom("n", "s") {
			t.Fatalf("fresh bucket after eviction refused token %d", i)
		}
	}
}

func TestLimitsMapsStayBounded(t *testing.T) {
	l := NewLimits(10*time.Second, 5, time.Hour)
	l.maxNodes = 8
	l.maxSessionsPerNode = 4
	now, _ := fakeClock(time.Unix(1000, 0))
	l.now = now
	admitted := 0
	for i := 0; i < 40; i++ {
		if l.AllowFrom(fmt.Sprintf("id:%d", i), "s") {
			admitted++
		}
	}
	if n, _ := l.Tracked(); n > 8 || admitted != 8 {
		t.Fatalf("nodes=%d admitted=%d, want <=8 tracked and the rest refused (fail closed)", n, admitted)
	}
	// many sessions from one tracked node share an overflow bucket
	for i := 0; i < 500; i++ {
		l.AllowFrom("id:0", fmt.Sprintf("sess-%d", i))
	}
	if _, s := l.Tracked(); s > 8*5 {
		t.Fatalf("session buckets unbounded: %d", s)
	}
	// an enormous claimed session id cannot inflate keys
	l.AllowFrom("id:0", strings.Repeat("x", 1<<16))
	for _, n := range l.nodes {
		for k := range n.sessions {
			if len(k) > maxSessionKeyLen+len("sha256:")+64 {
				t.Fatalf("unbounded session key len %d", len(k))
			}
		}
	}
}

func rawPost(t *testing.T, base, target string, in Inbound) (*http.Response, Result) {
	t.Helper()
	b, _ := json.Marshal(in)
	resp, err := http.Post(base+"/v1/inbox/"+url.PathEscape(target), "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var res Result
	_ = json.NewDecoder(resp.Body).Decode(&res)
	return resp, res
}

func TestInbox429CarriesRetryAfterOnLimiter(t *testing.T) {
	f := newFix(t, nil, nil)
	go func() {
		for range f.got {
		}
	}()
	f.r.limits = NewLimits(10*time.Second, 2, 7*time.Second) // node cap 4
	var last *http.Response
	var lastRes Result
	for i := 0; i < 8; i++ {
		last, lastRes = rawPost(t, f.srv.URL, "sid-a", Inbound{FromHost: "node-1", FromSession: fmt.Sprintf("rot-%d", i), FromName: "orch", Body: fmt.Sprintf("b%d", i)})
		if last.StatusCode == 429 {
			break
		}
	}
	if last.StatusCode != 429 || lastRes.Verdict != "RATE_LIMITED" {
		t.Fatalf("want 429 RATE_LIMITED, got %d %+v", last.StatusCode, lastRes)
	}
	ra, err := strconv.Atoi(last.Header.Get("Retry-After"))
	if err != nil || ra < 1 || ra > 7 {
		t.Fatalf("Retry-After=%q err=%v, want integer seconds in 1..7", last.Header.Get("Retry-After"), err)
	}
	// the reason states the limiter's configured values, not the relay defaults
	if want := "node or session burst exhausted (2 per session, 4 per node, refill 1 per 7s)"; lastRes.Reason != want {
		t.Fatalf("reason %q, want %q", lastRes.Reason, want)
	}
}

func TestLimitsDescribe(t *testing.T) {
	for _, c := range []struct {
		l    *Limits
		want string
	}{
		{NewLimits(10*time.Second, 50, time.Second), "50 per session, 100 per node, refill 1/s"},
		{NewLimits(0, 0, 0), "50 per session, 100 per node, refill 1/s"}, // defaults
		{NewLimits(10*time.Second, 3, 500*time.Millisecond), "3 per session, 6 per node, refill 1 per 500ms"},
	} {
		if got := c.l.Describe(); got != c.want {
			t.Fatalf("Describe() = %q, want %q", got, c.want)
		}
	}
}

func TestUnsupportedProviderNeverBuildsComposerQueue(t *testing.T) {
	f := newFix(t, nil, nil)
	f.r.limits = NewLimits(10*time.Second, 500, time.Second)
	f.r.tmux = &fakeTmux{idle: false}
	sid := "codex:node-2:4242:100"
	f.r.locals = append(f.r.locals, discover.Local{Session: discover.Session{SessionID: sid, Tool: "codex", Inbox: discover.InboxTmux}})
	for i := 0; i < tmuxQueueCap+1; i++ {
		resp, res := rawPost(t, f.srv.URL, sid, Inbound{FromHost: "node-1", FromSession: "s", FromName: "orch", Body: fmt.Sprintf("held %d", i)})
		if resp.StatusCode != 409 || res.Verdict != "UNSUPPORTED" {
			t.Fatalf("unexpected %d %+v", resp.StatusCode, res)
		}
	}
	if f.r.tmuxq.depth(sid) != 0 {
		t.Fatal("unsupported input queued for injection")
	}
}
