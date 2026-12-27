package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/tsauth"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/wire"
)

// fakeInbox is a receiving Claude session: reads to EOF, closes silently.
func fakeInbox(t *testing.T, dir, name string, got chan<- []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			all, _ := io.ReadAll(c)
			c.Close()
			got <- all
		}
	}()
	return path
}

type fix struct {
	r     *Relay
	srv   *httptest.Server
	got   chan []byte
	sockA string
	sockB string
	peer  chan Inbound // what the fake remote relay received on a reply
}

func newFix(t *testing.T, whois tsauth.Whois, nodes []string) *fix {
	t.Helper()
	dir := t.TempDir()
	got := make(chan []byte, 8)
	sockA := fakeInbox(t, dir, "a.sock", got)
	sockB := fakeInbox(t, dir, "b.sock", got)
	peer := make(chan Inbound, 8)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in Inbound
		_ = json.NewDecoder(req.Body).Decode(&in)
		peer <- in
		writeJSON(w, 202, Result{Verdict: "QUEUED", ToSession: req.URL.Path})
	}))
	t.Cleanup(remote.Close)
	cfg := Config{
		Host:        "node-2",
		Listen:      "198.51.100.2:7420",
		Peers:       map[string]string{"node-1": strings.TrimPrefix(remote.URL, "http://")},
		AllowNodes:  nodes,
		AllowTags:   []string{"tag:agent-host"},
		ReplyDir:    filepath.Join(dir, "r"),
		DevLoopback: true,
	}
	r, err := New(cfg, whois, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	locals := []discover.Local{
		{Session: discover.Session{SessionID: "sid-a", Name: "alpha", Inbox: discover.InboxUDS, Tool: "claude"}, SocketPath: sockA},
		{Session: discover.Session{SessionID: "sid-b", Name: "dup", Inbox: discover.InboxUDS, Tool: "claude"}, SocketPath: sockB},
		{Session: discover.Session{SessionID: "sid-c", Name: "dup", Inbox: discover.InboxUDS, Tool: "claude"}, SocketPath: filepath.Join(dir, "c.sock")},
		{Session: discover.Session{SessionID: "sid-d", Name: "nosock", Inbox: discover.InboxNone, Tool: "claude"}},
	}
	r.disc = func(context.Context) (discover.Report, []discover.Local) {
		rep := discover.Report{Schema: discover.Schema, Host: "node-2", ObservedAt: time.Now()}
		for _, l := range locals {
			rep.Sessions = append(rep.Sessions, l.Session)
		}
		return rep, locals
	}
	r.Rescan(context.Background())
	srv := httptest.NewServer(r.Handler())
	t.Cleanup(func() { srv.Close(); r.closeReplies() })
	return &fix{r: r, srv: srv, got: got, sockA: sockA, sockB: sockB, peer: peer}
}

func post(t *testing.T, url string, in Inbound) (Result, int) {
	t.Helper()
	res, code, err := PostInbox(context.Background(), nil, strings.TrimPrefix(url, "http://"), in.MsgID, in)
	if err != nil {
		t.Fatal(err)
	}
	return res, code
}

// A free-text target with a space, '?' or '#' is one path segment, not cut at
// the query or fragment.
func TestPostInboxEscapesTarget(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotPath = req.URL.EscapedPath()
		writeJSON(w, 404, Result{Verdict: "NO_SESSION"})
	}))
	defer srv.Close()
	_, code, err := PostInbox(context.Background(), nil, strings.TrimPrefix(srv.URL, "http://"), "my session?x#y", Inbound{FromHost: "node-1", FromName: "n", Body: "b"})
	if err != nil || code != 404 || gotPath != "/v1/inbox/my%20session%3Fx%23y" {
		t.Fatalf("code=%d err=%v path=%q", code, err, gotPath)
	}
}

func TestInboxDeliversWithRewrittenSender(t *testing.T) {
	f := newFix(t, nil, nil)
	in := Inbound{FromHost: "node-1", FromSession: "sid-remote", FromName: "orch", Body: "hello from node-1", MsgID: "sid-a"}
	res, code := post(t, f.srv.URL, in)
	if code != 202 || res.Verdict != "QUEUED" {
		t.Fatalf("%d %+v", code, res)
	}
	if res.FromAs != "node-1/orch" || res.ToSession != "sid-a" || !strings.HasPrefix(res.ReplyTo, "uds:") {
		t.Fatalf("%+v", res)
	}
	select {
	case b := <-f.got:
		var fr wire.Frame
		if err := json.Unmarshal(b, &fr); err != nil {
			t.Fatal(err)
		}
		if fr.MsgV != 1 || fr.Type != "user" || fr.Priority != "next" || fr.From != res.ReplyTo || fr.MsgID != res.MsgID {
			t.Fatalf("frame %+v", fr)
		}
		if !strings.Contains(fr.Message.Content, `from-name="node-1/orch"`) || !strings.Contains(fr.Message.Content, "\nhello from node-1\n") {
			t.Fatalf("content %q", fr.Message.Content)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("inbox got nothing")
	}
	// identical body again inside the window: dropped, inbox untouched
	res, code = post(t, f.srv.URL, in)
	if code != 200 || res.Verdict != "DROPPED_DUPLICATE" {
		t.Fatalf("%d %+v", code, res)
	}
	select {
	case b := <-f.got:
		t.Fatalf("duplicate reached the inbox: %q", b)
	case <-time.After(200 * time.Millisecond):
	}
}

// A free-text session name (spaces, a quote) used to cost the whole message a
// 422; it now arrives under its safe form, and the envelope never carries the
// raw characters.
func TestInboxFreeTextSenderNameDelivers(t *testing.T) {
	f := newFix(t, nil, nil)
	cases := []struct{ name, want string }{
		{"orch fleet mesh", "node-1/orch-fleet-mesh"},
		{`say "hi" <now>`, "node-1/say-hi-now"},
		{"  ", "node-1/sid-remote"},
	}
	for i, c := range cases {
		in := Inbound{FromHost: "node-1", FromSession: "sid-remote", FromName: c.name, Body: fmt.Sprintf("free-text name %d", i), MsgID: "sid-a"}
		res, code := post(t, f.srv.URL, in)
		if code != 202 || res.Verdict != "QUEUED" || res.FromAs != c.want {
			t.Fatalf("%q: %d %+v", c.name, code, res)
		}
		select {
		case b := <-f.got:
			var fr wire.Frame
			if err := json.Unmarshal(b, &fr); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(fr.Message.Content, `from-name="`+c.want+`"`) {
				t.Fatalf("%q: content %q", c.name, fr.Message.Content)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%q: inbox got nothing", c.name)
		}
	}
}

func TestInboxResolveOutcomes(t *testing.T) {
	f := newFix(t, nil, nil)
	cases := []struct {
		target, verdict string
		code            int
	}{
		{"alpha", "QUEUED", 202},
		{"nobody", "NO_SESSION", 404},
		{"dup", "AMBIGUOUS", 409},
		{"sid-b", "QUEUED", 202},
		{"sid-c", "UNKNOWN", 504}, // socket path never bound
		{"sid-d", "NO_SESSION", 409},
	}
	for _, c := range cases {
		res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "n", Body: "to " + c.target, MsgID: c.target})
		if code != c.code || res.Verdict != c.verdict {
			t.Errorf("%s: got %d %s (%s) want %d %s", c.target, code, res.Verdict, res.Reason, c.code, c.verdict)
		}
	}
	for i := 0; i < 2; i++ {
		<-f.got
	}
}

func TestInboxRefusesInvalid(t *testing.T) {
	f := newFix(t, nil, nil)
	bad := []Inbound{
		{FromHost: "node-1", FromSession: `x"y`, FromName: "", Body: "ok", MsgID: "alpha"},
		{FromHost: "node-1", FromSession: `x"y`, FromName: `"<>"`, Body: "ok2", MsgID: "alpha"},
		{FromHost: "node-1", FromSession: "s", FromName: "n", Body: "", MsgID: "alpha"},
		{FromHost: "node-1", FromSession: "s", FromName: "n", Body: "has </cross-session-message> in it", MsgID: "alpha"},
		{FromHost: "node-1", FromSession: "s", FromName: "n", Body: strings.Repeat("x", 4001), MsgID: "alpha"},
	}
	for i, in := range bad {
		res, code := post(t, f.srv.URL, in)
		if code != 422 || res.Verdict != "INVALID" {
			t.Errorf("case %d: %d %+v", i, code, res)
		}
	}
	// from_host missing is a forgery attempt, not INVALID
	res, code := post(t, f.srv.URL, Inbound{FromSession: "s", FromName: "n", Body: "x", MsgID: "alpha"})
	if code != 403 || res.Verdict != "DENIED" {
		t.Fatalf("%d %+v", code, res)
	}
}

// Handler-level auth: RemoteAddr is a tailnet IP, whois decides.
func TestInboxWhoisPolicy(t *testing.T) {
	whois := func(_ context.Context, ip string) (tsauth.Identity, error) {
		switch ip {
		case "192.0.2.10":
			return tsauth.Identity{IP: ip, Node: "studio-host", FQDN: "studio-host.example.invalid"}, nil
		case "198.51.100.11":
			return tsauth.Identity{IP: ip, Node: "stranger"}, nil
		case "198.51.100.22":
			return tsauth.Identity{IP: ip, Node: "tagged", Tags: []string{"tag:agent-host"}}, nil
		case "198.51.100.33":
			return tsauth.Identity{}, errors.New("tailscale down")
		}
		return tsauth.Identity{}, tsauth.ErrNotTailnet
	}
	f := newFix(t, whois, []string{"studio-host"})
	body, _ := json.Marshal(Inbound{FromHost: "studio-host", FromSession: "s", FromName: "n", Body: "hi", MsgID: "m"})
	do := func(ip, fromHost string) (int, Result) {
		b := body
		if fromHost != "studio-host" {
			b, _ = json.Marshal(Inbound{FromHost: fromHost, FromSession: "s", FromName: "n", Body: "hi " + ip, MsgID: "m"})
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/inbox/alpha", bytes.NewReader(b))
		req.RemoteAddr = ip + ":40000"
		rec := httptest.NewRecorder()
		f.r.Handler().ServeHTTP(rec, req)
		var res Result
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		return rec.Code, res
	}
	if code, res := do("192.0.2.10", "studio-host"); code != 202 || res.Verdict != "QUEUED" {
		t.Fatalf("allowlisted node: %d %+v", code, res)
	}
	<-f.got
	if code, res := do("198.51.100.22", "tagged"); code != 202 || res.Verdict != "QUEUED" {
		t.Fatalf("tagged node: %d %+v", code, res)
	}
	<-f.got
	if code, res := do("198.51.100.11", "stranger"); code != 403 || res.Verdict != "DENIED" {
		t.Fatalf("stranger: %d %+v", code, res)
	}
	if code, res := do("198.51.100.33", "x"); code != 403 || !strings.Contains(res.Reason, "whois UNKNOWN") {
		t.Fatalf("whois error must deny: %d %+v", code, res)
	}
	if code, res := do("198.51.100.99", "x"); code != 403 || res.Reason != "not a tailnet peer" {
		t.Fatalf("non-peer: %d %+v", code, res)
	}
	// authenticated as studio-host but claiming to be someone else
	if code, res := do("192.0.2.10", "studio-host-2"); code != 403 || !strings.Contains(res.Reason, "not the authenticated node") {
		t.Fatalf("forged from_host: %d %+v", code, res)
	}
	select {
	case b := <-f.got:
		t.Fatalf("a denied message reached the inbox: %q", b)
	case <-time.After(200 * time.Millisecond):
	}
}

// A reply written by the local session to the reply socket is forwarded to
// the remote sender's relay with the local session's identity, not the
// envelope's claim.
func TestReplyForwardedToOrigin(t *testing.T) {
	f := newFix(t, nil, nil)
	res, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "sid-remote", FromName: "orch", Body: "ping", MsgID: "alpha"})
	if code != 202 {
		t.Fatalf("%d %+v", code, res)
	}
	<-f.got
	replyPath := strings.TrimPrefix(res.ReplyTo, "uds:")
	// the local session "alpha" replies from its own socket
	fr, _ := wire.NewFrame("uds:"+f.sockA, "alpha", wire.ModePrompting, "pong\nline 2")
	line, _ := fr.Line()
	c, err := net.Dial("unix", replyPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write(line)
	// a status control frame on the same connection
	st := map[string]any{"type": "control", "action": "peer_message_status", "status": "accepted", "orig_msg_id": res.MsgID, "from": "uds:" + f.sockA}
	sb, _ := json.Marshal(st)
	_, _ = c.Write(append(sb, '\n'))
	c.Close()
	select {
	case in := <-f.peer:
		if in.FromHost != "node-2" || in.FromSession != "sid-a" || in.FromName != "alpha" || in.Body != "pong\nline 2" {
			t.Fatalf("forwarded %+v", in)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("origin relay received nothing")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.r.mu.RLock()
		ev, ok := f.r.statuses[res.MsgID]
		f.r.mu.RUnlock()
		if ok {
			if ev.Status != "accepted" {
				t.Fatalf("status %+v", ev)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("status frame not recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// a reply whose from socket is not a known local session is dropped
	c2, _ := net.Dial("unix", replyPath)
	fr2, _ := wire.NewFrame("uds:/nowhere/x.sock", "alpha", wire.ModePrompting, "forged")
	l2, _ := fr2.Line()
	_, _ = c2.Write(l2)
	c2.Close()
	select {
	case in := <-f.peer:
		t.Fatalf("forged reply forwarded: %+v", in)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestLimits(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLimits(10*time.Second, 3, time.Second)
	l.now = func() time.Time { return now }
	if l.Duplicate("s", "a") || !l.Duplicate("s", "a") || l.Duplicate("t", "a") {
		t.Fatal("dedupe keyed on target+body")
	}
	now = now.Add(11 * time.Second)
	if l.Duplicate("s", "a") {
		t.Fatal("window should have expired")
	}
	for i := 0; i < 3; i++ {
		if !l.Allow("k") {
			t.Fatalf("burst %d refused", i)
		}
	}
	if l.Allow("k") {
		t.Fatal("4th in burst allowed")
	}
	now = now.Add(time.Second)
	if !l.Allow("k") {
		t.Fatal("refill did not restore a token")
	}
}

func TestBodyOf(t *testing.T) {
	env := wire.Envelope("uds:/x", "n", wire.ModePrompting, "body\ntwo")
	if got := bodyOf(env); got != "body\ntwo" {
		t.Fatalf("%q", got)
	}
	if got := bodyOf("bare"); got != "bare" {
		t.Fatalf("%q", got)
	}
}

func TestConfigValidate(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	bad := []Config{
		{},
		{Host: "a"},
		{Host: "a", Listen: "0.0.0.0:7420", AllowNodes: []string{"x"}},
		{Host: "a", Listen: ":7420", AllowNodes: []string{"x"}},
		{Host: "a", Listen: "198.51.100.11:7420"},
	}
	for i, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("case %d accepted: %+v", i, c)
		}
	}
	c := Config{Host: "a", Listen: "198.51.100.11:7420", AllowNodes: []string{"x"}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.ReplyDir != "/run/user/1000/fleet-mesh" || c.MaxChars != 4000 || time.Duration(c.DiscoverEvery) != 15*time.Second {
		t.Fatalf("defaults %+v", c)
	}
}

func TestDefaultRuntimeDir(t *testing.T) {
	if got, err := defaultRuntimeDir("/custom/runtime", 1000, t.TempDir()); err != nil || got != "/custom/runtime" {
		t.Fatalf("explicit XDG_RUNTIME_DIR: got %q, err %v", got, err)
	}
	root := t.TempDir()
	base := filepath.Join(root, "1000")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := defaultRuntimeDir("", 1000, root)
	if runtime.GOOS == "linux" {
		if err != nil || got != base {
			t.Fatalf("private Linux runtime dir: got %q, err %v", got, err)
		}
		link := filepath.Join(root, "2000")
		if err := os.Symlink(base, link); err != nil {
			t.Fatal(err)
		}
		if got, err := defaultRuntimeDir("", 2000, root); err == nil || got != "" {
			t.Fatalf("symlink runtime dir should refuse: got %q, err %v", got, err)
		}
		if err := os.Chmod(base, 0o755); err != nil {
			t.Fatal(err)
		}
		if got, err := defaultRuntimeDir("", 1000, root); err == nil || got != "" {
			t.Fatalf("world-readable Linux runtime dir should refuse: got %q, err %v", got, err)
		}
	} else if err == nil || got != "" {
		t.Fatalf("non-Linux without XDG should refuse: got %q, err %v", got, err)
	}
}

// fakeTmux is a Codex pane: idle or busy, records what was typed.
type fakeTmux struct {
	mu    sync.Mutex
	idle  bool
	fail  bool
	typed []string
}

func (f *fakeTmux) Capture(context.Context, string, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.idle {
		return "some output\n\n› Ask Codex to do anything\n  model · cwd\n  ? for shortcuts\n", nil
	}
	return "working...\n› half typed message\n", nil
}

func (f *fakeTmux) SendLine(_ context.Context, socket, target, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("shim refused send-keys")
	}
	f.typed = append(f.typed, socket+"|"+target+"|"+text)
	return nil
}

func TestCodexTmuxDeliveryRefused(t *testing.T) {
	f := newFix(t, nil, nil)
	ft := &fakeTmux{idle: true}
	f.r.tmux = ft
	sid := "codex:node-2:4242:100"
	f.r.locals = append(f.r.locals, discover.Local{Session: discover.Session{SessionID: sid, Name: "codex", Tool: "codex", Inbox: discover.InboxTmux, Tmux: "lane:0.0"}})
	for _, idle := range []bool{true, false} {
		ft.idle = idle
		res, code := f.r.Deliver(context.Background(), sid, Inbound{FromHost: "node-1", FromSession: "s", FromName: "orch", Body: "neutral test"})
		if code != 409 || res.Verdict != "UNSUPPORTED" || len(ft.typed) != 0 || f.r.tmuxq.depth(sid) != 0 {
			t.Fatalf("terminal fallback: %d %+v", code, res)
		}
	}
}

func TestCodexAtPrompt(t *testing.T) {
	if !CodexAtPrompt("x\n› Ask Codex to do anything\n  footer\n") {
		t.Fatal("idle composer not detected")
	}
	if CodexAtPrompt("› Ask Codex to do anything\n" + strings.Repeat("output\n", 20)) {
		t.Fatal("prompt scrolled out of the tail must not count")
	}
	if CodexAtPrompt("› fix the tests please\n  footer\n") {
		t.Fatal("composer with text counted as idle")
	}
}

func TestSanitizeCodexTrigger(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"hello world", "hello world"},
		{"/help", " /help"},
		{"!rm -rf /", " !rm -rf /"},
		{"@file", " @file"},
		{"  /test", "   /test"},
		{"normal\n/command", "normal\n /command"},
		{"normal\n!cmd\n@mention", "normal\n !cmd\n @mention"},
	}
	for _, c := range cases {
		got := SanitizeCodexTrigger(c.in)
		if got != c.want {
			t.Errorf("SanitizeCodexTrigger(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestStatusEndpointAuthLog(t *testing.T) {
	var buf bytes.Buffer
	dir := t.TempDir()
	cfg := Config{
		Host:        "node-2",
		Listen:      "198.51.100.2:7420",
		AllowTags:   []string{"tag:agent-host"},
		ReplyDir:    filepath.Join(dir, "r"),
		DevLoopback: false,
	}
	r, err := New(cfg, nil, slog.New(slog.NewJSONHandler(&buf, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/status/nonexistent-id", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 from loopback without devLoopback, got %d", resp.StatusCode)
	}
	if !strings.Contains(buf.String(), `"where":"status"`) {
		t.Fatalf("expected log with where:status, got %s", buf.String())
	}
}
