package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

var (
	claudeBinding = accounting.Binding{Provider: "claude", AccountSlot: "acct-01", SessionID: "sess-1"}
	codexBinding  = accounting.Binding{Provider: "codex-1", AccountSlot: "codex-acct-01", SessionID: "thread-1"}
)

const (
	resultMatch   = `{"type":"result","subtype":"success","session_id":"sess-1","total_cost_usd":1.25,"result":"ok"}`
	resultOther   = `{"type":"result","session_id":"sess-2","total_cost_usd":9.5}`
	resultNoCost  = `{"type":"result","session_id":"sess-1","num_turns":3}`
	resultZero    = `{"type":"result","session_id":"sess-1","total_cost_usd":0}`
	resultLater   = `{"type":"result","session_id":"sess-1","total_cost_usd":2.5}`
	assistantLine = `{"type":"assistant","session_id":"sess-1","message":{"content":"hi"}}`
)

func writeReport(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func usdOf(t *testing.T, b accounting.Binding, native []byte) float64 {
	t.Helper()
	r, err := accounting.Project(b, native)
	if err != nil || r.USD == nil {
		t.Fatalf("project: %+v %v", r, err)
	}
	return *r.USD
}

func TestReadSpendReportSelection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		b       accounting.Binding
		content string
		found   bool
		hasUSD  bool // false: found but dollar-less, or not found
		want    float64
	}{
		{"claude match among stream lines", claudeBinding, assistantLine + "\n" + resultMatch + "\n", true, true, 1.25},
		{"claude non-matching session", claudeBinding, assistantLine + "\n" + resultOther + "\n", false, false, 0},
		{"claude missing total_cost_usd is found but dollar-less", claudeBinding, resultNoCost + "\n", true, false, 0},
		{"claude explicit zero", claudeBinding, resultZero + "\n", true, true, 0},
		{"claude truncated last line falls back to the previous result", claudeBinding, resultMatch + "\n" + `{"type":"result","session_id":"sess-1","total_cos`, true, true, 1.25},
		{"claude only a truncated line", claudeBinding, `{"type":"result","session_id":"sess-1","total_cos`, false, false, 0},
		{"claude duplicate result: last wins", claudeBinding, resultMatch + "\n" + resultLater + "\n", true, true, 2.5},
		{"claude last line without newline", claudeBinding, assistantLine + "\n" + resultLater, true, true, 2.5},
		{"claude matching result then foreign result", claudeBinding, resultMatch + "\n" + resultOther + "\n", true, true, 1.25},
		{"empty file", claudeBinding, "", false, false, 0},
		{"codex pretty single document", codexBinding, "{\n  \"threadUsage\": {\n    \"threadId\": \"thread-1\",\n    \"estimatedUsageUsdMicros\": 2500000\n  }\n}\n", true, true, 2.5},
		{"codex jsonl last poll wins", codexBinding, `{"threadUsage":{"threadId":"thread-1","estimatedUsageUsdMicros":1000000}}` + "\n" + `{"threadUsage":{"threadId":"thread-1","estimatedUsageUsdMicros":3000000}}` + "\n", true, true, 3},
		{"codex other thread", codexBinding, `{"threadUsage":{"threadId":"thread-2","estimatedUsageUsdMicros":1000000}}` + "\n", false, false, 0},
		{"codex no thread usage is not an identified report", codexBinding, `{"rateLimits":{"primary":{"usedPercent":40}}}` + "\n", false, false, 0},
		{"codex tokens only is found but dollar-less", codexBinding, `{"threadUsage":{"threadId":"thread-1","total_tokens":40000}}` + "\n", true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "r.report")
			writeReport(t, path, tc.content)
			native, observed, found, err := ReadSpendReport(path, tc.b)
			if err != nil || found != tc.found {
				t.Fatalf("found=%v err=%v native=%q", found, err, native)
			}
			if !found {
				return
			}
			if observed.IsZero() {
				t.Fatal("no observation time")
			}
			r, perr := accounting.Project(tc.b, native)
			if perr != nil {
				t.Fatal(perr)
			}
			if !tc.hasUSD {
				if r.USD != nil {
					t.Fatalf("dollar-less report became %v", *r.USD)
				}
				return
			}
			if r.USD == nil || *r.USD != tc.want {
				t.Fatalf("usd %v want %v", r.USD, tc.want)
			}
		})
	}
}

func TestReadSpendReportRefusesSymlinkAndMissing(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere")
	writeReport(t, target, resultMatch+"\n")
	link := filepath.Join(dir, "p.report")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, _, found, err := ReadSpendReport(link, claudeBinding); err == nil || found {
		t.Fatalf("symlink followed: found=%v err=%v", found, err)
	}
	if _, _, found, err := ReadSpendReport(filepath.Join(dir, "absent"), claudeBinding); err != nil || found {
		t.Fatalf("missing file: found=%v err=%v", found, err)
	}
}

func TestReadSpendReportOverlongLineIsSkipped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.report")
	huge := `{"type":"assistant","blob":"` + strings.Repeat("x", accounting.MaxReportBytes+10) + `"}`
	writeReport(t, path, huge+"\n"+resultMatch+"\n")
	native, _, found, err := ReadSpendReport(path, claudeBinding)
	if err != nil || !found || usdOf(t, claudeBinding, native) != 1.25 {
		t.Fatalf("found=%v err=%v", found, err)
	}
}

// spendHarness wires an agent, a recording fake controller and a scripted runner.
type spendHarness struct {
	t     *testing.T
	state string
	srv   *httptest.Server
	mu    sync.Mutex
	posts []accounting.Report
	code  int
	run   *FakeRunner
	now   time.Time
}

const (
	spendID    = "spend-0001"
	spendUnit  = "job-spend-0001.scope"
	spendSlice = "agent-job_spend_0001.slice"
	sliceKey   = "systemctl --user show agent-job_spend_0001.slice -p Id,LoadState,TasksCurrent"
)

func newSpendHarness(t *testing.T, b accounting.Binding) *spendHarness {
	t.Helper()
	h := &spendHarness{t: t, state: filepath.Join(t.TempDir(), "state"), code: 204, now: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/hosts/node-9/spend" {
			w.WriteHeader(404)
			return
		}
		var rep accounting.Report
		if err := json.Unmarshal(body, &rep); err != nil {
			w.WriteHeader(400)
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.code == 204 {
			h.posts = append(h.posts, rep)
		}
		w.WriteHeader(h.code)
	}))
	t.Cleanup(h.srv.Close)
	h.run = &FakeRunner{Script: map[string]fakeResp{}}
	spec := LaunchSpec{Schema: SchemaLaunch, Kind: KindJob, PlacementID: spendID, Cmd: []string{"true"}, SpendBinding: &b}
	if err := RegisterSpend(h.state, spec, h.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *spendHarness) agent() *Agent {
	return &Agent{
		Hid: "node-9", StateDir: h.state, Runner: h.run, Now: func() time.Time { return h.now },
		Client: &Client{BaseURL: h.srv.URL, HTTP: h.srv.Client()},
	}
}

func (h *spendHarness) scope(state string) { // present | absent
	if state == "present" {
		h.run.Script[listUnitsKey] = fakeResp{out: []byte(`[{"unit":"` + spendUnit + `","load":"loaded","active":"active","sub":"running"}]`)}
		slicesKey := "systemctl --user show -p Id,Slice,Result " + spendUnit
		h.run.Script[slicesKey] = fakeResp{out: []byte("Id=" + spendUnit + "\nSlice=" + spendSlice + "\n")}
	} else {
		h.run.Script[listUnitsKey] = fakeResp{out: []byte("[]")}
	}
}

func (h *spendHarness) slice(tasks string) {
	h.run.Script[sliceKey] = fakeResp{out: []byte("Id=" + spendSlice + "\nLoadState=loaded\nTasksCurrent=" + tasks + "\n")}
}

func (h *spendHarness) report(content string, mtime time.Time) {
	p := SpendReportPath(h.state, spendID)
	writeReport(h.t, p, content)
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		h.t.Fatal(err)
	}
}

func (h *spendHarness) posted() []accounting.Report {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]accounting.Report(nil), h.posts...)
}

func TestTickSpendRunningThenFinalIsIdempotentAcrossRestart(t *testing.T) {
	h := newSpendHarness(t, claudeBinding)
	obs := h.now.Add(-10 * time.Minute)
	h.scope("present")
	h.report(assistantLine+"\n"+resultMatch+"\n", obs)

	a := h.agent()
	tick, err := a.TickSpend(context.Background())
	if err != nil || tick.Submitted != 1 || tick.Final != 0 {
		t.Fatalf("running tick %+v %v", tick, err)
	}
	p := h.posted()
	if len(p) != 1 || p[0].Final || p[0].PlacementID != spendID || p[0].Binding != claudeBinding || !p[0].ObservedAt.Equal(obs) || usdOf(t, claudeBinding, p[0].Native) != 1.25 {
		t.Fatalf("running post %+v", p)
	}
	// Same report, same scope state: nothing more, also from a restarted agent.
	for _, ag := range []*Agent{a, h.agent()} {
		if tick, err := ag.TickSpend(context.Background()); err != nil || tick.Submitted != 0 {
			t.Fatalf("repeat tick %+v %v", tick, err)
		}
	}
	// A pane still holds the slice after the launch scope vanished: still non-final.
	h.scope("absent")
	h.slice("2")
	if tick, err := h.agent().TickSpend(context.Background()); err != nil || tick.Submitted != 0 {
		t.Fatalf("busy slice must not finalize and nothing changed: %+v %v", tick, err)
	}
	// Scope and slice idle: one final.
	h.slice("0")
	tick, err = h.agent().TickSpend(context.Background())
	if err != nil || tick.Submitted != 1 || tick.Final != 1 {
		t.Fatalf("final tick %+v %v", tick, err)
	}
	p = h.posted()
	if len(p) != 2 || !p[1].Final || !p[1].ObservedAt.Equal(obs) {
		t.Fatalf("final post %+v", p)
	}
	// Duplicate final (and a restart) submits nothing.
	for i := 0; i < 2; i++ {
		if tick, err := h.agent().TickSpend(context.Background()); err != nil || tick.Submitted != 0 || len(h.posted()) != 2 {
			t.Fatalf("duplicate final %+v %v posts=%d", tick, err, len(h.posted()))
		}
	}
}

func TestTickSpendNeverSubmitsUnknown(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"no report file", ""},
		{"non-matching session", resultOther + "\n"},
		{"missing total_cost_usd", resultNoCost + "\n"},
		{"only a truncated line", `{"type":"result","session_id":"sess-1","total_`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSpendHarness(t, claudeBinding)
			if tc.content != "" {
				h.report(tc.content, h.now.Add(-time.Minute))
			}
			for _, state := range []string{"present", "absent"} {
				h.scope(state)
				h.slice("0")
				if tick, err := h.agent().TickSpend(context.Background()); err != nil || tick.Submitted != 0 {
					t.Fatalf("%s: %+v %v", state, tick, err)
				}
			}
			if n := len(h.posted()); n != 0 {
				t.Fatalf("%d reports submitted for an unknown spend", n)
			}
		})
	}
}

func TestTickSpendExplicitZeroIsSubmitted(t *testing.T) {
	h := newSpendHarness(t, claudeBinding)
	h.scope("absent")
	h.slice("0")
	h.report(resultZero+"\n", h.now.Add(-time.Minute))
	tick, err := h.agent().TickSpend(context.Background())
	p := h.posted()
	if err != nil || tick.Submitted != 1 || len(p) != 1 || !p[0].Final || usdOf(t, claudeBinding, p[0].Native) != 0 {
		t.Fatalf("zero %+v %v %+v", tick, err, p)
	}
}

func TestTickSpendCodexReport(t *testing.T) {
	h := newSpendHarness(t, codexBinding)
	h.scope("present")
	h.report(`{"threadUsage":{"threadId":"thread-1","estimatedUsageUsdMicros":2500000}}`+"\n", h.now.Add(-time.Minute))
	tick, err := h.agent().TickSpend(context.Background())
	p := h.posted()
	if err != nil || tick.Submitted != 1 || len(p) != 1 || p[0].Provider != "codex-1" || usdOf(t, codexBinding, p[0].Native) != 2.5 {
		t.Fatalf("codex %+v %v %+v", tick, err, p)
	}
}

func TestTickSpendControllerRefusalIsRetriedNotRecorded(t *testing.T) {
	h := newSpendHarness(t, claudeBinding)
	h.scope("present")
	h.report(resultMatch+"\n", h.now.Add(-time.Minute))
	h.mu.Lock()
	h.code = 500
	h.mu.Unlock()
	if tick, err := h.agent().TickSpend(context.Background()); err == nil || tick.Submitted != 0 {
		t.Fatalf("refused submit must surface: %+v %v", tick, err)
	}
	h.mu.Lock()
	h.code = 204
	h.mu.Unlock()
	if tick, err := h.agent().TickSpend(context.Background()); err != nil || tick.Submitted != 1 {
		t.Fatalf("retry %+v %v", tick, err)
	}
}

func TestTickSpendUnitListFailureSubmitsNothing(t *testing.T) {
	h := newSpendHarness(t, claudeBinding)
	h.report(resultMatch+"\n", h.now.Add(-time.Minute))
	h.run.Script[listUnitsKey] = fakeResp{err: errors.New("systemctl unavailable")}
	if tick, err := h.agent().TickSpend(context.Background()); err == nil || tick.Submitted != 0 || len(h.posted()) != 0 {
		t.Fatalf("%+v %v", tick, err)
	}
}

func TestTickSpendNoBindingsMakesNoCalls(t *testing.T) {
	r := &FakeRunner{}
	a := &Agent{Hid: "node-9", StateDir: t.TempDir(), Runner: r, Client: &Client{BaseURL: "http://127.0.0.1:1"}}
	if tick, err := a.TickSpend(context.Background()); err != nil || tick.Bound != 0 || len(r.Calls) != 0 {
		t.Fatalf("%+v %v calls=%v", tick, err, r.Calls)
	}
}

func TestTickSpendDropsUnresolvedRecordAfterRetention(t *testing.T) {
	h := newSpendHarness(t, claudeBinding)
	h.scope("absent")
	h.slice("0")
	h.now = h.now.Add(spendRetain + 2*time.Hour)
	if _, err := h.agent().TickSpend(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(spendFile(h.state, spendID, bindingSuffix)); !os.IsNotExist(err) {
		t.Fatalf("record kept: %v", err)
	}
	if len(h.posted()) != 0 {
		t.Fatal("a dropped record must not submit")
	}
}

func TestRegisterSpendRefusesRebindAndIsIdempotent(t *testing.T) {
	state := t.TempDir()
	spec := LaunchSpec{Schema: SchemaLaunch, Kind: KindAgent, PlacementID: "p-0001", Cmd: []string{"claude"}, SpendBinding: &claudeBinding}
	now := time.Now()
	if err := RegisterSpend(state, spec, now); err != nil {
		t.Fatal(err)
	}
	if err := RegisterSpend(state, spec, now.Add(time.Hour)); err != nil {
		t.Fatalf("identical rebind: %v", err)
	}
	other := claudeBinding
	other.SessionID = "sess-9"
	spec.SpendBinding = &other
	if err := RegisterSpend(state, spec, now); err == nil {
		t.Fatal("placement rebound to another session")
	}
	if err := RegisterSpend("relative/dir", spec, now); err == nil {
		t.Fatal("relative state dir accepted")
	}
	fi, err := os.Stat(spendFile(state, "p-0001", bindingSuffix))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("binding record mode: %v %v", fi, err)
	}
	raw, _ := os.ReadFile(spendFile(state, "p-0001", bindingSuffix))
	if bytes.Contains(raw, []byte("claude\"")) && bytes.Contains(raw, []byte(`"cmd"`)) {
		t.Fatalf("record carries the command: %s", raw)
	}
}

func TestLaunchSpendBindingExportsReportPathAndRefusals(t *testing.T) {
	state := t.TempDir()
	b := claudeBinding
	spec := LaunchSpec{Schema: SchemaLaunch, Kind: KindJob, PlacementID: "spend-0001", Cmd: []string{"sh", "-c", "true"}, StateDir: state, SpendBinding: &b}
	argv := launchArgv(spec)
	want := SpendReportEnv + "=" + filepath.Join(state, "spend", "spend-0001.report")
	found := false
	for _, a := range argv {
		if a == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("argv lacks %s: %q", want, argv)
	}
	// Reserved key cannot be supplied by the caller.
	bad := spec
	bad.Env = map[string]string{SpendReportEnv: "/etc/passwd"}
	if Validate(bad) == "" {
		t.Fatal("caller env overrides the report path")
	}
	// An invalid binding is refused before anything runs.
	bad = spec
	bb := accounting.Binding{Provider: "codex-1", AccountSlot: "codex-acct-02", SessionID: "x-1"}
	bad.SpendBinding = &bb
	f := &launchFakeRunner{}
	if res, err := Launch(context.Background(), f, bad); err != nil || res.State != "refused" || len(f.calls) != 0 {
		t.Fatalf("%+v %v %v", res, err, f.calls)
	}
	// No absolute state_dir: refused, nothing run.
	bad = spec
	bad.StateDir = ""
	if res, err := Launch(context.Background(), f, bad); err != nil || res.State != "refused" || len(f.calls) != 0 {
		t.Fatalf("%+v %v %v", res, err, f.calls)
	}
	// Without a binding nothing is exported (backward compatible).
	none := spec
	none.SpendBinding = nil
	for _, a := range launchArgv(none) {
		if strings.HasPrefix(a, SpendReportEnv+"=") {
			t.Fatal("report path exported without a binding")
		}
	}
	// The additive field is omitted from JSON when unset.
	raw, _ := json.Marshal(none)
	if strings.Contains(string(raw), "spend_binding") {
		t.Fatalf("unbound spec carries spend_binding: %s", raw)
	}
}

func TestRunCollectsSpendOnItsOwnCadence(t *testing.T) {
	h := newSpendHarness(t, claudeBinding)
	h.scope("present")
	h.report(resultMatch+"\n", h.now.Add(-time.Minute))
	a := h.agent()
	a.Probe = func(context.Context) probe.Report { return probe.Report{} }
	a.LoadavgPath = filepath.Join(t.TempDir(), "loadavg")
	a.SpendEvery = 20 * time.Millisecond
	a.ProbeEvery, a.HeartbeatEvery, a.ServicesEvery = time.Hour, time.Hour, time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	deadline := time.After(1500 * time.Millisecond)
	for len(h.posted()) == 0 {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("no spend report submitted by Run")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
	if n := len(h.posted()); n != 1 {
		t.Fatalf("%d posts, want exactly one (idempotent)", n)
	}
	// Negative disables the collector.
	h2 := newSpendHarness(t, claudeBinding)
	h2.scope("present")
	h2.report(resultMatch+"\n", h2.now.Add(-time.Minute))
	b := h2.agent()
	b.Probe = a.Probe
	b.LoadavgPath = a.LoadavgPath
	b.SpendEvery = -1
	b.ProbeEvery, b.HeartbeatEvery, b.ServicesEvery = time.Hour, time.Hour, time.Hour
	ctx2, cancel2 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel2()
	_ = b.Run(ctx2)
	if n := len(h2.posted()); n != 0 {
		t.Fatalf("disabled collector posted %d", n)
	}
}
