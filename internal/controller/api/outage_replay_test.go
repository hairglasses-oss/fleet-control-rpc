package api

// Agent degraded mode, proven end to end. A real agent (its own
// heartbeat, controller watch and job-exit receipts) talks to a real
// controller (this Server over the SQLite store) through a transport that
// can be cut. The controller is down longer than the lease TTL and the
// controller-alert threshold, then comes back as a NEW Server on the same
// store file, as a restart does, and its tick expires the stale leases. The
// running scope must never be touched, and the first heartbeat after the
// restart must replay the agent's state: the expired lease of the live unit is
// renewed under its own placement, the placement stays RUNNING, and the exit
// receipt of a job that ended during the outage is settled and acknowledged.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/tick"
)

// cutTransport delivers each client request to the current controller handler
// as if it came from remote, or fails like a refused dial while h is nil.
type cutTransport struct {
	mu     sync.Mutex
	h      http.Handler
	remote string
	posts  int
	failed int
}

func (c *cutTransport) set(h http.Handler) { c.mu.Lock(); c.h = h; c.mu.Unlock() }

func (c *cutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	h := c.h
	c.posts++
	if h == nil {
		c.failed++
	}
	c.mu.Unlock()
	if h == nil {
		return nil, errors.New("dial tcp 192.0.2.10:8080: connect: connection refused")
	}
	var body []byte
	if req.Body != nil {
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(req.Body); err != nil {
			return nil, err
		}
		body = buf.Bytes()
	}
	in := httptest.NewRequest(req.Method, req.URL.RequestURI(), bytes.NewReader(body))
	in.Header = req.Header.Clone()
	in.RemoteAddr = c.remote
	w := httptest.NewRecorder()
	h.ServeHTTP(w, in)
	res := w.Result()
	res.Request = req
	return res, nil
}

// hostRunner plays systemd and tmux for one host. live is the set of running
// scopes; finished maps an ended job's slice to its final counters. Every
// argv is recorded so the test can prove nothing was stopped or launched.
type hostRunner struct {
	mu       sync.Mutex
	live     []string
	finished []string
	calls    [][]string
}

func (h *hostRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	argv := append([]string{name}, args...)
	h.calls = append(h.calls, argv)
	line := strings.Join(argv, " ")
	type row struct {
		Unit   string `json:"unit"`
		Load   string `json:"load"`
		Active string `json:"active"`
		Sub    string `json:"sub"`
	}
	switch {
	case strings.HasSuffix(line, "agent-*.scope job-*.scope"):
		rows := []row{}
		for _, u := range h.live {
			rows = append(rows, row{Unit: u, Load: "loaded", Active: "active", Sub: "running"})
		}
		return json.Marshal(rows)
	case strings.HasSuffix(line, "agent-agent_*.slice agent-job_*.slice"):
		rows := []row{}
		for _, s := range h.finished {
			rows = append(rows, row{Unit: s, Load: "loaded", Active: "active", Sub: "active"})
		}
		return json.Marshal(rows)
	case name == "systemctl" && len(args) > 2 && args[1] == "show" && strings.HasSuffix(args[2], ".slice"):
		return []byte("Id=" + args[2] + "\nTasksCurrent=0\nCPUUsageNSec=2000000000\nMemoryPeak=1048576\nIOReadBytes=10\nIOWriteBytes=20\n"), nil
	case name == "tmux":
		return []byte("4242\n"), nil
	}
	return nil, errors.New("hostRunner: unexpected " + line)
}

// mutating reports every recorded call that could stop, kill or start work.
func (h *hostRunner) mutating() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, argv := range h.calls {
		line := strings.Join(argv, " ")
		for _, verb := range []string{" stop ", " kill ", "systemd-run", "kill-session", "kill-server", " terminate", " reset-failed"} {
			if strings.Contains(" "+line+" ", verb) {
				out = append(out, line)
				break
			}
		}
	}
	return out
}

func readControllerJSON(t *testing.T, dir string) agent.ControllerStatus {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "controller.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st agent.ControllerStatus
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestControllerOutageReplay(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fcp.db")
	r := newQRigAt(t, dbPath, &qLauncher{})
	const hid = "studio-host"
	r.host(hid, 4)

	// Two running placements with leases: p1 an agent that outlives the
	// outage, p2 a job that ends during it.
	for _, p := range []struct{ id, kind string }{{"p-0001", agent.KindAgent}, {"p-0002", agent.KindJob}} {
		pl := model.Placement{
			PlacementID: p.id, Kind: p.kind,
			Request:  model.Request{Schema: model.SchemaRun, Kind: p.kind, Cmd: []string{"true"}, Holder: hid + "/sess-a"},
			State:    model.PlQueued,
			Decision: model.Decision{At: t0, Reason: "test"}, CreatedAt: t0,
		}
		if err := r.st.CreatePlacement(ctx, pl); err != nil {
			t.Fatal(err)
		}
		unit := agent.LaunchSpec{Kind: p.kind, PlacementID: p.id}.Unit()
		if _, err := r.st.Acquire(ctx, hid, p.id, hid+"/sess-a", unit, t0); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{model.PlLaunching, model.PlRunning} {
			if err := r.st.SetPlacementState(ctx, p.id, s, t0, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	unitP1 := agent.LaunchSpec{Kind: agent.KindAgent, PlacementID: "p-0001"}.Unit()
	unitP2 := agent.LaunchSpec{Kind: agent.KindJob, PlacementID: "p-0002"}.Unit()
	sliceP2 := agent.LaunchSpec{Kind: agent.KindJob, PlacementID: "p-0002"}.PlacementSlice()

	runner := &hostRunner{live: []string{unitP1, unitP2}}
	rt := &cutTransport{h: r.h, remote: addrNode1}
	state := t.TempDir()
	loadavg := filepath.Join(state, "loadavg")
	bootID := filepath.Join(state, "boot_id")
	if err := os.WriteFile(loadavg, []byte("0.5 0.4 0.3 1/2 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bootID, []byte("00000000-0000-4000-8000-000000009007\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	a := &agent.Agent{
		Hid: hid, StateDir: state, Runner: runner,
		Client:      &agent.Client{BaseURL: "http://fcp.test:8080", HTTP: &http.Client{Transport: rt}},
		Now:         r.now,
		Log:         lockedWriter{&logMu, &logBuf},
		LoadavgPath: loadavg, PressureDir: filepath.Join(state, "no-psi"), BootIDPath: bootID,
	}

	// Up: one heartbeat renews both leases.
	if _, err := a.TickHeartbeat(ctx); err != nil {
		t.Fatalf("heartbeat before outage: %v", err)
	}
	if st := readControllerJSON(t, state); st.State != agent.CtlOK {
		t.Fatalf("controller.json before outage: %+v", st)
	}

	// Down: the controller is gone for 6 minutes (> LeaseTTL 90 s and >
	// ControllerAlertAfter 5 min). p2 ends at minute 2 and leaves its exit
	// receipt; p1 keeps running. Every 30 s heartbeat post fails.
	rt.set(nil)
	_ = r.st.Close() // the old process and its store handle are gone
	down := r.now()
	for i := 1; i <= 12; i++ {
		r.advance(30 * time.Second)
		if i == 4 {
			runner.mu.Lock()
			runner.live, runner.finished = []string{unitP1}, []string{sliceP2}
			runner.mu.Unlock()
			rc := accounting.ExitReceipt{
				Schema: accounting.ExitSchema, PlacementID: "p-0002", Unit: unitP2,
				StartedAt: t0, EndedAt: r.now(), ExitCode: 0,
			}
			if err := accounting.WriteReceipt(filepath.Join(state, "job-exits"), rc); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.TickHeartbeat(ctx); err == nil {
			t.Fatalf("heartbeat %d during the outage reported success", i)
		}
		st := readControllerJSON(t, state)
		want := agent.CtlDegraded
		if r.now().Sub(down.Add(30*time.Second)) >= agent.ControllerAlertAfter { // FailingSince is the first failed post
			want = agent.CtlUnreachable
		}
		if st.State != want || st.ConsecutiveFailures != i {
			t.Fatalf("minute %.1f: controller.json %s/%d, want %s/%d", r.now().Sub(down).Minutes(), st.State, st.ConsecutiveFailures, want, i)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "job-exits", "p-0002.json")); err != nil {
		t.Fatalf("the exit receipt must be kept while the controller is down: %v", err)
	}
	if hb, err := os.ReadFile(filepath.Join(state, "heartbeat.json")); err != nil || !strings.Contains(string(hb), unitP1) {
		t.Fatalf("heartbeat.json must still be written locally during the outage: %v", err)
	}

	// Restart: a new Server over the same store file. Its first tick expires
	// both leases (the outage outlived the TTL) and marks the host offline.
	r2 := newQRigAt(t, dbPath, &qLauncher{})
	r2.clk = r.now()
	tk := &tick.Ticker{Store: r2.st, Now: r2.now}
	if err := tk.Once(ctx); err != nil {
		t.Fatalf("tick after restart: %v", err)
	}
	for _, id := range []string{"p-0001", "p-0002"} {
		p, err := r2.st.Placement(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if p.State != model.PlRunning {
			t.Fatalf("%s: an expired lease must not settle a running operation, state %s", id, p.State)
		}
	}
	if sn, err := r2.st.Snapshot(ctx, hid); err != nil || len(sn.Leases) != 0 {
		t.Fatalf("the restart tick should have expired both leases: %+v %v", sn.Leases, err)
	}

	// Back: the next heartbeat replays the agent's state.
	rt.set(r2.h)
	r2.advance(30 * time.Second)
	if _, err := a.TickHeartbeat(ctx); err != nil {
		t.Fatalf("first heartbeat after restart: %v", err)
	}
	st := readControllerJSON(t, state)
	if st.State != agent.CtlOK || st.ConsecutiveFailures != 0 || st.FailingSince != nil {
		t.Fatalf("controller.json after restart: %+v", st)
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if strings.Count(logs, "ALERT controller unreachable") != 1 || !strings.Contains(logs, "controller reachable again after") {
		t.Fatalf("want one ALERT line and one recovery line, log:\n%s", logs)
	}
	sn, err := r2.st.Snapshot(ctx, hid)
	if err != nil {
		t.Fatal(err)
	}
	if len(sn.Leases) != 1 || sn.Leases[0].PlacementID != "p-0001" || sn.Leases[0].Unit != unitP1 {
		t.Fatalf("the live unit's lease must be renewed under its own placement: %+v", sn.Leases)
	}
	p1, err := r2.st.Placement(ctx, "p-0001")
	if err != nil || p1.State != model.PlRunning {
		t.Fatalf("p1 after replay: %+v %v", p1.State, err)
	}
	p2, err := r2.st.Placement(ctx, "p-0002")
	if err != nil || p2.ExitCode == nil || *p2.ExitCode != 0 {
		t.Fatalf("p2's exit receipt must settle it on replay: %+v %v", p2, err)
	}
	if _, err := os.Stat(filepath.Join(state, "job-exits", "p-0002.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the acknowledged receipt must be removed: %v", err)
	}

	// The running scope was never touched: list/show/tmux reads only.
	if m := runner.mutating(); len(m) != 0 {
		t.Fatalf("the agent ran mutating commands across the outage: %q", m)
	}
	if rt.failed != 12 {
		t.Fatalf("failed posts %d, want 12", rt.failed)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
