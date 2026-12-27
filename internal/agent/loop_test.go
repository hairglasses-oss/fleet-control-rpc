package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

type fakeResp struct {
	out []byte
	err error
}

// FakeRunner records argv and serves scripted outputs keyed by the joined
// command line. Unscripted commands return empty output and no error.
type FakeRunner struct {
	mu     sync.Mutex
	Script map[string]fakeResp
	Calls  [][]string
}

func (f *FakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	argv := append([]string{name}, args...)
	f.Calls = append(f.Calls, argv)
	r := f.Script[strings.Join(argv, " ")]
	return r.out, r.err
}

const tsKey = "tailscale status --self --json"

const listUnitsKey = "systemctl --user list-units --all --plain --no-legend --output=json agent-*.scope job-*.scope"

// emptyUnitsRunner is a FakeRunner whose list-units reads as no placed scopes.
func emptyUnitsRunner() *FakeRunner {
	return &FakeRunner{Script: map[string]fakeResp{listUnitsKey: {out: []byte("[]")}}}
}

var fixedNow = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)

func newAgent(t *testing.T, r Runner, rep probe.Report) *Agent {
	t.Helper()
	return &Agent{
		Hid:         "node-9",
		StateDir:    filepath.Join(t.TempDir(), "state"),
		Runner:      r,
		Probe:       func(ctx context.Context) probe.Report { return rep },
		Now:         func() time.Time { return fixedNow },
		LoadavgPath: filepath.Join(t.TempDir(), "loadavg"),
	}
}

func sampleReport() probe.Report {
	return probe.Report{
		Schema:     probe.Schema,
		Host:       "node-9",
		ObservedAt: fixedNow,
		Seats:      probe.Seats{Count: 3, NProc: 16, MemAvailableB: 40 << 30, SeatBytes: 12 << 30, State: probe.StateObserved},
	}
}

func TestTickProbeTag(t *testing.T) {
	tests := []struct {
		name string
		resp fakeResp
		want string
	}{
		{"agent-host", fakeResp{out: []byte(`{"Self":{"Tags":["tag:agent-host"]}}`)}, "agent-host"},
		{"mobile", fakeResp{out: []byte(`{"Self":{"Tags":["tag:mobile"]}}`)}, "mobile"},
		{"both prefers agent-host", fakeResp{out: []byte(`{"Self":{"Tags":["tag:mobile","tag:agent-host"]}}`)}, "agent-host"},
		{"other tag", fakeResp{out: []byte(`{"Self":{"Tags":["tag:svc"]}}`)}, "unknown"},
		{"no tags", fakeResp{out: []byte(`{"Self":{}}`)}, "unknown"},
		{"runner error", fakeResp{err: errors.New("tailscaled down")}, "unknown"},
		{"bad json", fakeResp{out: []byte(`not json`)}, "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fr := &FakeRunner{Script: map[string]fakeResp{tsKey: tc.resp}}
			a := newAgent(t, fr, sampleReport())
			hr, err := a.TickProbe(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if hr.Tag != tc.want {
				t.Fatalf("tag %q want %q", hr.Tag, tc.want)
			}
			if hr.Schema != SchemaHost || hr.Hid != "node-9" {
				t.Fatalf("schema/hid %q %q", hr.Schema, hr.Hid)
			}
			if want := [][]string{{"tailscale", "status", "--self", "--json"}}; !reflect.DeepEqual(fr.Calls, want) {
				t.Fatalf("calls %q want %q", fr.Calls, want)
			}
			b, err := os.ReadFile(filepath.Join(a.StateDir, "host-report.json"))
			if err != nil {
				t.Fatal(err)
			}
			var got HostReport
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if got.Tag != tc.want || got.Hid != "node-9" || got.Report.Seats.Count != 3 || got.Report.Host != "node-9" {
				t.Fatalf("file content %+v", got)
			}
			ents, _ := os.ReadDir(a.StateDir)
			if len(ents) != 1 {
				t.Fatalf("temp file left behind: %v", ents)
			}
		})
	}
}

func TestTickProbeWriteFailure(t *testing.T) {
	a := newAgent(t, &FakeRunner{}, sampleReport())
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.StateDir = filepath.Join(blocker, "sub")
	if _, err := a.TickProbe(context.Background()); err == nil || !strings.Contains(err.Error(), "state dir") {
		t.Fatalf("want state dir error, got %v", err)
	}
}

func okOrNotImpl(t *testing.T, err error) {
	t.Helper()
	if err != nil && !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("unexpected error %v", err)
	}
}

func readHeartbeat(t *testing.T, a *Agent) Heartbeat {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(a.StateDir, "heartbeat.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hb Heartbeat
	if err := json.Unmarshal(b, &hb); err != nil {
		t.Fatal(err)
	}
	return hb
}

func TestTickHeartbeat(t *testing.T) {
	tests := []struct {
		name      string
		probeFirt bool
		loadavg   *string // nil = file absent
		wantLoad  float64
		wantSeats int
		wantState string
		wantNProc int
		wantErr   string // substring required in the error ("" = none beyond units)
	}{
		{"after probe", true, ptr("0.52 0.40 0.30 1/200 123\n"), 0.52, 3, probe.StateObserved, 16, ""},
		{"before any probe", false, ptr("2.00 1 1 1/1 1\n"), 2.0, 0, probe.StateUnknown, 0, ""},
		{"loadavg missing", true, nil, 0, 3, probe.StateObserved, 16, "load1"},
		{"loadavg garbage", true, ptr("abc\n"), 0, 3, probe.StateObserved, 16, "load1"},
		{"loadavg empty", true, ptr(""), 0, 3, probe.StateObserved, 16, "load1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newAgent(t, emptyUnitsRunner(), sampleReport())
			if tc.loadavg != nil {
				if err := os.WriteFile(a.LoadavgPath, []byte(*tc.loadavg), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.probeFirt {
				if _, err := a.TickProbe(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			hb, err := a.TickHeartbeat(context.Background())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
			}
			if hb.Schema != SchemaHeartbeat || hb.Hid != "node-9" || !hb.At.Equal(fixedNow) {
				t.Fatalf("header %+v", hb)
			}
			if hb.Load1 != tc.wantLoad || hb.Seats.Count != tc.wantSeats || hb.Seats.State != tc.wantState || hb.NProc != tc.wantNProc {
				t.Fatalf("load=%v seats=%d state=%q nproc=%d", hb.Load1, hb.Seats.Count, hb.Seats.State, hb.NProc)
			}
			if hb.Units == nil {
				t.Fatal("Units must be an empty slice, not nil, on the wire")
			}
			got := readHeartbeat(t, a)
			if got.Load1 != tc.wantLoad || got.Seats.Count != tc.wantSeats || got.NProc != tc.wantNProc {
				t.Fatalf("file content %+v", got)
			}
		})
	}
}

func ptr(s string) *string { return &s }

func TestTickServicesNoop(t *testing.T) {
	tests := []struct {
		name string
		a    *Agent
	}{
		{"client nil", &Agent{Mirror: &Mirror{Path: "/nonexistent/x"}}},
		{"mirror nil", &Agent{Client: &Client{BaseURL: "http://127.0.0.1:1"}}},
		{"both nil", &Agent{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, err := tc.a.TickServices(context.Background())
			if err != nil || !reflect.DeepEqual(st, MirrorState{}) {
				t.Fatalf("got %+v, %v", st, err)
			}
		})
	}
}

func TestRunTicksAndStops(t *testing.T) {
	fr := &FakeRunner{}
	a := newAgent(t, fr, sampleReport())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var n int
	a.Probe = func(ctx context.Context) probe.Report {
		n++
		if n == 3 { // third probe: the ticker has fired twice after the initial tick
			cancel()
		}
		return sampleReport()
	}
	a.ProbeEvery = time.Millisecond
	a.HeartbeatEvery = time.Hour
	a.ServicesEvery = time.Hour
	var log bytes.Buffer
	a.Log = &log
	err := a.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
	out := log.String()
	if c := strings.Count(out, "tick probe ok\n"); c < 3 {
		t.Fatalf("want >=3 probe ticks, log:\n%s", out)
	}
	for _, want := range []string{"tick heartbeat ", "tick services ok\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log missing %q:\n%s", want, out)
		}
	}
	// The heartbeat tick may log err= (stubbed ListUnits) but must never end Run.
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(line, "tick ") {
			t.Fatalf("unexpected log line %q", line)
		}
	}
}

func TestRunSurvivesTickError(t *testing.T) {
	// A write failure on every tick must be logged, not fatal.
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := newAgent(t, &FakeRunner{}, sampleReport())
	a.StateDir = filepath.Join(blocker, "sub")
	ctx, cancel := context.WithCancel(context.Background())
	var log bytes.Buffer
	a.Log = &log
	a.Probe = func(context.Context) probe.Report { cancel(); return sampleReport() }
	if err := a.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
	if !strings.Contains(log.String(), "tick probe err=state dir") {
		t.Fatalf("probe error not logged:\n%s", log.String())
	}
	if !strings.Contains(log.String(), "tick heartbeat err=") {
		t.Fatalf("heartbeat error not logged:\n%s", log.String())
	}
}
