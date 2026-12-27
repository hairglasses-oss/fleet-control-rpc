package drain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

var since = time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC) // 5:30 PM PST on Nov 7

// fakeStore overrides the two reads the notifier makes. Any other Store
// method panics on the nil embedded interface, which is the point: the
// notifier must not call them.
type fakeStore struct {
	model.Store
	mu       sync.Mutex
	hosts    []model.Host
	sessions map[string][]model.Session
	stale    map[string]bool
	snapErr  error
}

func (f *fakeStore) setStale(hid string, stale bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stale == nil {
		f.stale = map[string]bool{}
	}
	f.stale[hid] = stale
}

func (f *fakeStore) Snapshots(context.Context) ([]model.HostSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapErr != nil {
		return nil, f.snapErr
	}
	out := make([]model.HostSnapshot, 0, len(f.hosts))
	for _, h := range f.hosts {
		out = append(out, model.HostSnapshot{Host: h})
	}
	return out, nil
}

func (f *fakeStore) Sessions(_ context.Context, hid string, _ time.Time) ([]model.Session, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[hid], f.stale[hid], nil
}

func (f *fakeStore) setHost(h model.Host) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.hosts {
		if f.hosts[i].Hid == h.Hid {
			f.hosts[i] = h
			return
		}
	}
	f.hosts = append(f.hosts, h)
}

func (f *fakeStore) setSessions(hid string, ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ss []model.Session
	for _, id := range ids {
		ss = append(ss, model.Session{SessionID: id, Tool: "claude", Inbox: "uds"})
	}
	f.sessions[hid] = ss
}

// posted is one request the relay stub received.
type posted struct {
	Path string
	In   relay.Inbound
}

// relayStub is a fleet-mesh relay stand-in answering with a scripted result.
type relayStub struct {
	srv  *httptest.Server
	mu   sync.Mutex
	got  []posted
	code int
	body string
}

func newRelayStub(t *testing.T) *relayStub {
	t.Helper()
	s := &relayStub{code: 200, body: `{"verdict":"QUEUED","reason":"queued for the session"}`}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var in relay.Inbound
		_ = json.Unmarshal(raw, &in)
		s.mu.Lock()
		s.got = append(s.got, posted{Path: r.Method + " " + r.URL.EscapedPath(), In: in})
		code, body := s.code, s.body
		s.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *relayStub) requests() []posted {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]posted(nil), s.got...)
}

func (s *relayStub) script(code int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.code, s.body = code, body
}

func (s *relayStub) hostPort(t *testing.T) (string, int) {
	t.Helper()
	u := strings.TrimPrefix(s.srv.URL, "http://")
	h, p, err := net.SplitHostPort(u)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(p)
	return h, port
}

func httpPost(c *http.Client) func(context.Context, string, []byte) (int, []byte, error) {
	return func(ctx context.Context, url string, body []byte) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b, nil
	}
}

type rig struct {
	n      *Notifier
	st     *fakeStore
	stub   *relayStub
	events []Event
	logs   []string
	host   model.Host
}

func newRig(t *testing.T) *rig {
	t.Helper()
	stub := newRelayStub(t)
	addr, port := stub.hostPort(t)
	r := &rig{st: &fakeStore{sessions: map[string][]model.Session{}}, stub: stub}
	r.host = model.Host{
		Hid: "node-2", RegistryName: "studio-host-2", Tag: model.TagAgentHost, State: model.HostDraining,
		StateSince: since, StateReason: "operator maintenance window", MagicDNS: addr,
	}
	r.st.setHost(r.host)
	r.n = &Notifier{
		Store: r.st, Post: httpPost(&http.Client{Timeout: 5 * time.Second}), RelayPort: port, FromHost: "studio-host",
		Now:      func() time.Time { return since.Add(time.Minute) },
		Logf:     func(f string, a ...any) { r.logs = append(r.logs, f) },
		Evidence: func(e Event) { r.events = append(r.events, e) },
	}
	return r
}

func (r *rig) check(t *testing.T) {
	t.Helper()
	if err := r.n.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
}

func TestOneMessagePerSessionPerTransition(t *testing.T) {
	r := newRig(t)
	r.st.setSessions("node-2", "s-one", "s-two")
	r.check(t)

	got := r.stub.requests()
	if len(got) != 2 {
		t.Fatalf("posts %d, want 2: %+v", len(got), got)
	}
	paths := []string{got[0].Path, got[1].Path}
	if paths[0] != "POST /v1/inbox/s-one" || paths[1] != "POST /v1/inbox/s-two" {
		t.Errorf("paths %v", paths)
	}
	in := got[0].In
	if in.FromHost != "studio-host" || in.FromSession != "fleet-controller" || in.FromName != "fleet-controller" {
		t.Errorf("sender fields: %+v", in)
	}
	for _, want := range []string{
		"host node-2 is draining", "reason operator maintenance window", "Nov 7, 2026 5:30 PM PST",
		"no new placements will land here", "not being stopped or migrated", "checkpoint your work", "no new fleet_run placements",
	} {
		if !strings.Contains(in.Body, want) {
			t.Errorf("message lacks %q: %s", want, in.Body)
		}
	}

	if len(r.events) != 2 {
		t.Fatalf("events %+v", r.events)
	}
	ev := r.events[0]
	if ev.Hid != "node-2" || ev.SessionID != "s-one" || ev.Verdict != "QUEUED" || ev.HTTPStatus != 200 || ev.State != model.HostDraining || !ev.StateSince.Equal(since) {
		t.Errorf("event %+v", ev)
	}
	if !strings.Contains(ev.Reason, "not shown delivered or read") {
		t.Errorf("QUEUED must be reported as queued, not delivered: %q", ev.Reason)
	}
	if len(r.logs) != 2 {
		t.Errorf("logs %v", r.logs)
	}
}

func TestNoResendOnSecondCheck(t *testing.T) {
	r := newRig(t)
	r.st.setSessions("node-2", "s-one")
	r.check(t)
	r.check(t)
	r.check(t)
	if n := len(r.stub.requests()); n != 1 {
		t.Errorf("posts %d after three checks, want 1", n)
	}
}

func TestResendAfterStateSinceChanges(t *testing.T) {
	r := newRig(t)
	r.st.setSessions("node-2", "s-one")
	r.check(t)

	// Back to active, then draining again with a new state_since.
	h := r.host
	h.State, h.StateSince = model.HostActive, since.Add(time.Hour)
	r.st.setHost(h)
	r.check(t)
	if n := len(r.stub.requests()); n != 1 {
		t.Fatalf("an active host was messaged: %d posts", n)
	}
	h.State, h.StateSince, h.StateReason = model.HostDraining, since.Add(2*time.Hour), "second drain"
	r.st.setHost(h)
	r.check(t)
	got := r.stub.requests()
	if len(got) != 2 || !strings.Contains(got[1].In.Body, "reason second drain") {
		t.Fatalf("posts %+v", got)
	}

	// A change of state_since without passing through active also re-notifies
	// (draining to mobile is a new transition).
	h.State, h.StateSince = model.HostMobile, since.Add(3*time.Hour)
	r.st.setHost(h)
	r.check(t)
	if n := len(r.stub.requests()); n != 3 {
		t.Errorf("posts %d after draining->mobile, want 3", n)
	}
}

func TestSessionThatAppearsLaterIsToldOnce(t *testing.T) {
	r := newRig(t)
	r.check(t) // no sessions yet: nothing to send, nothing marked done for the host
	if n := len(r.stub.requests()); n != 0 {
		t.Fatalf("posts %d", n)
	}
	r.st.setSessions("node-2", "s-late")
	r.check(t)
	r.check(t)
	got := r.stub.requests()
	if len(got) != 1 || got[0].Path != "POST /v1/inbox/s-late" {
		t.Errorf("posts %+v", got)
	}
}

// The relay is down: every session is attempted and gets its own transport
// failure, and none is retried within the same state_since.
func TestUnreachableIsPerSessionAndNotRetried(t *testing.T) {
	r := newRig(t)
	r.st.setSessions("node-2", "s-one", "s-two", "s-three")
	var attempts int
	real := r.n.Post
	r.n.Post = func(ctx context.Context, url string, body []byte) (int, []byte, error) {
		attempts++
		return real(ctx, url, body)
	}
	r.stub.srv.Close() // the relay is down
	r.check(t)

	if attempts != 3 {
		t.Errorf("attempts %d, want 3: each session is posted to, a failure for one does not stop the rest", attempts)
	}
	if len(r.events) != 3 {
		t.Fatalf("events %+v", r.events)
	}
	for _, ev := range r.events {
		if ev.Verdict != VerdictUnreachable || ev.Reason == "" || strings.Contains(ev.Reason, "not attempted") {
			t.Errorf("event %+v: want an attempted UNREACHABLE carrying its own transport error", ev)
		}
	}
	r.check(t)
	if attempts != 3 || len(r.events) != 3 {
		t.Errorf("retried within the same state_since: attempts %d events %d", attempts, len(r.events))
	}
}

// One session's post fails at the transport; the sessions after it are still
// posted to and get the relay's own verdict.
func TestOneUnreachableDoesNotStopTheRest(t *testing.T) {
	r := newRig(t)
	r.st.setSessions("node-2", "s-one", "s-two", "s-three")
	real := r.n.Post
	r.n.Post = func(ctx context.Context, url string, body []byte) (int, []byte, error) {
		if strings.HasSuffix(url, "/v1/inbox/s-two") {
			return 0, nil, errors.New("dial tcp: connection reset by peer")
		}
		return real(ctx, url, body)
	}
	r.check(t)

	got := r.stub.requests()
	if len(got) != 2 || got[0].Path != "POST /v1/inbox/s-one" || got[1].Path != "POST /v1/inbox/s-three" {
		t.Fatalf("relay saw %+v, want posts for s-one and s-three", got)
	}
	want := map[string]string{"s-one": "QUEUED", "s-two": VerdictUnreachable, "s-three": "QUEUED"}
	if len(r.events) != 3 {
		t.Fatalf("events %+v", r.events)
	}
	for _, ev := range r.events {
		if ev.Verdict != want[ev.SessionID] {
			t.Errorf("session %s: verdict %s, want %s (%s)", ev.SessionID, ev.Verdict, want[ev.SessionID], ev.Reason)
		}
	}
}

func TestPostFunctionErrorIsUnreachable(t *testing.T) {
	r := newRig(t)
	r.st.setSessions("node-2", "s-one")
	r.n.Post = func(context.Context, string, []byte) (int, []byte, error) {
		return 0, nil, errors.New("dial tcp: i/o timeout")
	}
	r.check(t)
	if len(r.events) != 1 || r.events[0].Verdict != VerdictUnreachable || !strings.Contains(r.events[0].Reason, "i/o timeout") {
		t.Errorf("events %+v", r.events)
	}
}

func TestOnlyDrainingAndMobileAreNotified(t *testing.T) {
	r := newRig(t)
	for _, state := range []string{model.HostActive, model.HostOffline, model.HostUnverified} {
		h := r.host
		h.Hid, h.State = "host-"+state, state
		r.st.setHost(h)
		r.st.setSessions(h.Hid, "s-"+state)
	}
	r.st.setHost(model.Host{}) // appended junk row with no hid and no state: never notifiable
	r.check(t)
	if n := len(r.stub.requests()); n != 0 {
		t.Fatalf("hosts in active/offline/unverified were messaged: %+v", r.stub.requests())
	}

	h := r.host
	h.Hid, h.State = "ag-mobile", model.HostMobile
	r.st.setHost(h)
	r.st.setSessions("ag-mobile", "s-mobile")
	r.check(t)
	got := r.stub.requests()
	if len(got) != 1 || got[0].Path != "POST /v1/inbox/s-mobile" || !strings.Contains(got[0].In.Body, "host ag-mobile is draining as mobile") {
		t.Errorf("mobile host: %+v", got)
	}
}

func TestHostWithNoAddressIsSkippedAndLoggedOnce(t *testing.T) {
	r := newRig(t)
	h := r.host
	h.MagicDNS, h.TailnetIP = "", ""
	r.st.setHost(h)
	r.st.setSessions("node-2", "s-one")
	r.check(t)
	r.check(t)
	if n := len(r.stub.requests()); n != 0 {
		t.Fatalf("posted to a host with no address: %d", n)
	}
	if len(r.events) != 1 || r.events[0].Verdict != VerdictSkipped || !strings.Contains(r.events[0].Reason, "no magicdns") {
		t.Fatalf("events %+v", r.events)
	}
	if len(r.logs) != 1 {
		t.Errorf("logs %v, want the skip logged once", r.logs)
	}

	// The address shows up (a probe report landed): the session is told.
	addr, _ := r.stub.hostPort(t)
	h.TailnetIP = addr
	r.st.setHost(h)
	r.check(t)
	if got := r.stub.requests(); len(got) != 1 {
		t.Errorf("posts %+v", got)
	}
}

func TestAddressPrefersMagicDNSThenIP(t *testing.T) {
	if got := address(model.Host{MagicDNS: "node-2.example.invalid.", TailnetIP: "198.51.100.2"}); got != "node-2.example.invalid" {
		t.Errorf("got %q", got)
	}
	if got := address(model.Host{TailnetIP: "198.51.100.2"}); got != "198.51.100.2" {
		t.Errorf("got %q", got)
	}
	if got := address(model.Host{}); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestRelayVerdictsRecordedVerbatim(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		body    string
		verdict string
	}{
		{"no session", 404, `{"verdict":"NO_SESSION","reason":"no live local session"}`, "NO_SESSION"},
		{"denied", 403, `{"verdict":"DENIED","reason":"node controller has no admitted tag"}`, "DENIED"},
		{"rate limited", 429, `{"verdict":"RATE_LIMITED","reason":"burst"}`, "RATE_LIMITED"},
		{"not a result", 502, `<html>bad gateway</html>`, VerdictUnknown},
		{"empty verdict", 200, `{"reason":"hm"}`, VerdictUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.stub.script(tc.code, tc.body)
			r.st.setSessions("node-2", "s-one")
			r.check(t)
			if len(r.events) != 1 || r.events[0].Verdict != tc.verdict || r.events[0].HTTPStatus != tc.code {
				t.Errorf("events %+v", r.events)
			}
		})
	}
}

func TestSessionIDIsPathEscaped(t *testing.T) {
	r := newRig(t)
	r.st.setSessions("node-2", "codex:abc/def ghi")
	r.check(t)
	got := r.stub.requests()
	if len(got) != 1 || got[0].Path != "POST /v1/inbox/codex:abc%2Fdef%20ghi" {
		t.Errorf("posts %+v", got)
	}
}

func TestReasonIsQuotedOnOneLine(t *testing.T) {
	msg := Message(model.Host{Hid: "node-2", State: model.HostDraining, StateReason: "line one\nline two\x00" + strings.Repeat("y", 300), StateSince: since})
	if strings.ContainsAny(msg, "\n\x00") {
		t.Errorf("control characters in %q", msg)
	}
	// "line one line two " is 18 characters, so the cap leaves 182 y's.
	if !strings.Contains(msg, "line one line two ") || !strings.Contains(msg, strings.Repeat("y", 182)) || strings.Contains(msg, strings.Repeat("y", 183)) {
		t.Errorf("reason not capped at 200 characters: %q", msg)
	}
	if got := Message(model.Host{Hid: "node-2", State: model.HostDraining, StateSince: since}); !strings.Contains(got, "reason none given") {
		t.Errorf("empty reason: %q", got)
	}
}

func TestSnapshotErrorIsReturned(t *testing.T) {
	r := newRig(t)
	r.st.snapErr = errors.New("db locked")
	if err := r.n.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "db locked") {
		t.Errorf("err %v", err)
	}
}

// The relay allows a burst of 50 posts per sender, then one per second. A
// host with more sessions than that is paced, not left half-told.
func TestPacesPastTheRelayBurst(t *testing.T) {
	r := newRig(t)
	ids := make([]string, 0, relayBurst+10)
	for i := 0; i < relayBurst+10; i++ {
		ids = append(ids, fmt.Sprintf("s-%03d", i))
	}
	r.st.setSessions("node-2", ids...)
	var sleeps []time.Duration
	r.n.Sleep = func(_ context.Context, d time.Duration) { sleeps = append(sleeps, d) }
	r.check(t)

	if got := r.stub.requests(); len(got) != relayBurst+10 {
		t.Fatalf("posts %d, want %d", len(got), relayBurst+10)
	}
	if len(sleeps) != 10 {
		t.Fatalf("sleeps %d, want 10 (one before each post past the burst): %v", len(sleeps), sleeps)
	}
	for _, d := range sleeps {
		if d != relayPace {
			t.Errorf("sleep %v, want %v", d, relayPace)
		}
	}
	queued := 0
	for _, e := range r.events {
		if e.Verdict == "QUEUED" {
			queued++
		}
	}
	if queued != relayBurst+10 {
		t.Errorf("QUEUED events %d, want %d", queued, relayBurst+10)
	}

	// Exactly at the burst nothing waits.
	r2 := newRig(t)
	r2.st.setSessions("node-2", ids[:relayBurst]...)
	r2.n.Sleep = func(_ context.Context, d time.Duration) { t.Errorf("unexpected sleep %v at the burst boundary", d) }
	r2.check(t)
	if got := r2.stub.requests(); len(got) != relayBurst {
		t.Fatalf("posts %d, want %d", len(got), relayBurst)
	}
}

// A stale session list is not messaged: the deferral is recorded once, nobody
// is marked told, and the sessions are told when a fresh list arrives.
func TestStaleSessionListIsDeferredNotMessaged(t *testing.T) {
	r := newRig(t)
	r.st.setSessions("node-2", "s-one", "s-two")
	r.st.setStale("node-2", true)
	r.check(t)
	r.check(t)
	if n := len(r.stub.requests()); n != 0 {
		t.Fatalf("posted %d messages from a stale session list", n)
	}
	if len(r.events) != 1 || r.events[0].Verdict != VerdictSkipped || r.events[0].SessionID != "" ||
		!strings.Contains(r.events[0].Reason, "stale") {
		t.Fatalf("events %+v, want one host-level SKIPPED naming the stale list", r.events)
	}

	// The relay publishes again: both sessions are told, once.
	r.st.setStale("node-2", false)
	r.check(t)
	r.check(t)
	if got := r.stub.requests(); len(got) != 2 {
		t.Fatalf("posts after the list turned fresh: %+v", got)
	}
	if len(r.events) != 3 || r.events[1].Verdict != "QUEUED" || r.events[2].Verdict != "QUEUED" {
		t.Errorf("events %+v", r.events)
	}

	// Stale again within the same transition: recorded again, nothing re-sent.
	r.st.setStale("node-2", true)
	r.check(t)
	if len(r.stub.requests()) != 2 || len(r.events) != 4 || r.events[3].Verdict != VerdictSkipped {
		t.Errorf("second stale stretch: posts %d events %+v", len(r.stub.requests()), r.events)
	}
}
