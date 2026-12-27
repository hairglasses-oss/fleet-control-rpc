package agent

// Tests added after the lane verifiers refuted each piece for an unpinned
// rule from the mutation-testing guideline. Every test here kills a mutation one of
// the verifiers found surviving. Credential-shaped values are built from
// neutral parts so no secret-looking literal sits in the source.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func validSpec() LaunchSpec {
	return LaunchSpec{Schema: SchemaLaunch, Kind: KindAgent, PlacementID: "p-0001", Cmd: []string{"true"}}
}

// TestValidateEnvKeyAnchored: the key regexp is anchored at both ends.
func TestValidateEnvKeyAnchored(t *testing.T) {
	for _, k := range []string{"A B", "A=B", "A\n", "A-B", "a"} {
		s := validSpec()
		s.Env = map[string]string{k: "x"}
		if got := Validate(s); got == "" || !strings.Contains(got, "env key") {
			t.Errorf("key %q must be refused as an env key, got %q", k, got)
		}
	}
	s := validSpec()
	s.Env = map[string]string{"A_B9": "x"}
	if got := Validate(s); got != "" {
		t.Fatalf("valid key refused: %q", got)
	}
}

// TestValidateOpReference: a long, realistic op:// reference is allowed; a
// value that only starts with op:// is still checked by every other rule.
func TestValidateOpReference(t *testing.T) {
	ok := []string{"op://fleet-vault/some-long-item-name-with-many-characters/credential", "op://v/i/f", "op://Fleet Agents/garage node-1/access key"}
	for _, v := range ok {
		s := validSpec()
		s.Env = map[string]string{"TOKEN_REF": v}
		if got := Validate(s); got != "" {
			t.Errorf("op reference %q refused: %q", v, got)
		}
	}
	bad := []string{"op://x BEGIN marker", "op://" + strings.Repeat("x", 40) + " trailing", "op://a/b/c\n" + strings.Repeat("x", 40)}
	for _, v := range bad {
		s := validSpec()
		s.Env = map[string]string{"TOKEN_REF": v}
		if got := Validate(s); got == "" {
			t.Errorf("%q must not ride on the op:// prefix", v)
		} else if strings.Contains(got, v) {
			t.Errorf("refusal echoes the value: %q", got)
		}
	}
}

// TestValidateTwoBadKeysDeterministic: with two bad keys the reason names the
// alphabetically first one, every time.
func TestValidateTwoBadKeysDeterministic(t *testing.T) {
	for i := 0; i < 20; i++ {
		s := validSpec()
		s.Env = map[string]string{"zz bad": "1", "aa bad": "2", "OK": "3"}
		got := Validate(s)
		if !strings.Contains(got, "aa bad") || strings.Contains(got, "zz bad") {
			t.Fatalf("iteration %d: reason %q must name \"aa bad\" only", i, got)
		}
	}
}

type scriptRunner struct {
	calls [][]string
	fn    func(argv []string) ([]byte, error)
}

func (s *scriptRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	argv := append([]string{name}, args...)
	s.calls = append(s.calls, argv)
	return s.fn(argv)
}

// TestLaunchShowFailureIsUnknown: systemd-run succeeded but systemctl show
// failed: the scope may be running, so the state is unknown, not failed, and
// pids are still read.
func TestLaunchShowFailureIsUnknown(t *testing.T) {
	r := &scriptRunner{fn: func(argv []string) ([]byte, error) {
		switch argv[0] {
		case "systemd-run":
			return nil, nil
		case "systemctl":
			if argv[2] == "set-property" {
				return nil, nil
			}
			return nil, errors.New("bus down")
		case "tmux":
			return []byte("4242\n4243\n"), nil
		}
		return nil, errors.New("unexpected " + argv[0])
	}}
	res, err := Launch(context.Background(), r, validSpec())
	if err == nil || res.State != "unknown" || !strings.Contains(res.Reason, "systemctl show") {
		t.Fatalf("got %+v err=%v", res, err)
	}
	if len(res.Pids) != 2 || res.Pids[0] != 4242 || res.StartedAt.IsZero() {
		t.Fatalf("pids/started not read on unknown: %+v", res)
	}
	if len(r.calls) != 4 {
		t.Fatalf("calls %v", r.calls)
	}
}

// TestClientHeartbeatEscapesHid pins url.PathEscape on the heartbeat path.
func TestClientHeartbeatEscapesHid(t *testing.T) {
	var gotPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.EscapedPath())
		w.WriteHeader(204)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	if err := c.Heartbeat(context.Background(), Heartbeat{Schema: SchemaHeartbeat, Hid: "a b/c", Units: []UnitState{}}); err != nil {
		t.Fatal(err)
	}
	if p, _ := gotPath.Load().(string); p != "/v1/hosts/a%20b%2Fc/heartbeat" {
		t.Fatalf("path %q", p)
	}
}

// TestClientBodyCap: the response body read is bounded by maxBody.
func TestClientBodyCap(t *testing.T) {
	old := maxBody
	maxBody = 16
	defer func() { maxBody = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(strings.Repeat("E", 1000)))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	err := c.PutHost(context.Background(), HostReport{Schema: SchemaHost, Hid: "node-1"})
	if err == nil {
		t.Fatal("500 must be an error")
	}
	if strings.Count(err.Error(), "E") > 16 {
		t.Fatalf("body not capped: %d E's in %q", strings.Count(err.Error(), "E"), err.Error())
	}
}

// TestTickProbePublishes: with a Client the report is PUT, and the file is
// written even when the controller answers 500.
func TestTickProbePublishes(t *testing.T) {
	var puts int32
	var status int32 = 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/v1/hosts/node-9" {
			atomic.AddInt32(&puts, 1)
			var hr HostReport
			if json.NewDecoder(r.Body).Decode(&hr) != nil || hr.Schema != SchemaHost || hr.Hid != "node-9" {
				w.WriteHeader(400)
				return
			}
		}
		w.WriteHeader(int(atomic.LoadInt32(&status)))
	}))
	defer srv.Close()
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	a.Client = &Client{BaseURL: srv.URL}
	if _, err := a.TickProbe(context.Background()); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt32(&status, 500)
	if _, err := a.TickProbe(context.Background()); err == nil {
		t.Fatal("500 must surface as an error")
	}
	if atomic.LoadInt32(&puts) != 2 {
		t.Fatalf("puts=%d", puts)
	}
	if _, err := os.Stat(filepath.Join(a.StateDir, "host-report.json")); err != nil {
		t.Fatalf("file must be written regardless of publish result: %v", err)
	}
}

// TestTickHeartbeatPublishes: POSTed when units are known; NOT posted when
// list-units fails, because an empty list would read as "nothing running".
func TestTickHeartbeatPublishes(t *testing.T) {
	var posts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/hosts/node-9/heartbeat" {
			atomic.AddInt32(&posts, 1)
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	a.Client = &Client{BaseURL: srv.URL}
	if err := os.WriteFile(a.LoadavgPath, []byte("0.5 0.4 0.3 1/2 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.TickHeartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&posts) != 1 {
		t.Fatalf("posts=%d want 1", posts)
	}
	a.Runner = &FakeRunner{Script: map[string]fakeResp{listUnitsKey: {err: errors.New("bus down")}}}
	hb, err := a.TickHeartbeat(context.Background())
	if err == nil || !strings.Contains(err.Error(), "list units") {
		t.Fatalf("want list units error, got %v", err)
	}
	if atomic.LoadInt32(&posts) != 1 {
		t.Fatalf("a heartbeat with unknown units must not be posted (posts=%d)", posts)
	}
	if hb.Units == nil || len(hb.Units) != 0 {
		t.Fatalf("units %v", hb.Units)
	}
	if _, err := os.Stat(filepath.Join(a.StateDir, "heartbeat.json")); err != nil {
		t.Fatalf("file still written: %v", err)
	}
}

// TestHostTagPrecedence: agent-host wins over mobile whatever the order; a
// near-miss tag is unknown.
func TestHostTagPrecedence(t *testing.T) {
	cases := []struct {
		tags []string
		want string
	}{
		{[]string{"tag:mobile", "tag:agent-host"}, "agent-host"},
		{[]string{"tag:agent-host", "tag:mobile"}, "agent-host"},
		{[]string{"tag:agent-hostX"}, "unknown"},
		{[]string{"tag:mobile"}, "mobile"},
		{nil, "unknown"},
	}
	for _, c := range cases {
		b, _ := json.Marshal(map[string]any{"Self": map[string]any{"Tags": c.tags}})
		r := &FakeRunner{Script: map[string]fakeResp{tsKey: {out: b}, listUnitsKey: {out: []byte("[]")}}}
		a := newAgent(t, r, sampleReport())
		hr, _ := a.TickProbe(context.Background())
		if hr.Tag != c.want {
			t.Errorf("tags %v: got %q want %q", c.tags, hr.Tag, c.want)
		}
	}
}
