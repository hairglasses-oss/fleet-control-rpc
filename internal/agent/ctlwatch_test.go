package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestControllerWatch drives real heartbeat posts against a controller that
// answers, fails with 5xx, refuses with 4xx and goes away: controller.json
// reads ok, then degraded, then unreachable once failures span
// ControllerAlertAfter, with exactly one ALERT line; a 4xx counts as the
// controller answering; recovery logs one line and resets the outage.
func TestControllerWatch(t *testing.T) {
	var code atomic.Int32
	code.Store(204)
	// code < 0 drops the connection with no answer (controller gone).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := code.Load(); c >= 0 {
			w.WriteHeader(int(c))
			return
		}
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		_ = c.Close()
	}))
	defer srv.Close()

	clock := fixedNow
	var logBuf bytes.Buffer
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	a.Client = &Client{BaseURL: srv.URL}
	a.Now = func() time.Time { return clock }
	a.Log = &logBuf
	if err := os.WriteFile(a.LoadavgPath, []byte("0.5 0.4 0.3 1/2 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func() ControllerStatus {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(a.StateDir, "controller.json"))
		if err != nil {
			t.Fatal(err)
		}
		var st ControllerStatus
		if err := json.Unmarshal(b, &st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	tick := func(step time.Duration) ControllerStatus {
		t.Helper()
		clock = clock.Add(step)
		_, _ = a.TickHeartbeat(context.Background())
		return read()
	}

	st := tick(0)
	if st.Schema != SchemaControllerStatus || st.Hid != "node-9" || st.State != CtlOK || st.LastOK == nil || !st.LastOK.Equal(fixedNow) || st.FailingSince != nil || st.AlertAfterS != 300 {
		t.Fatalf("after a good post: %+v", st)
	}

	code.Store(503)
	st = tick(30 * time.Second)
	failStart := clock
	if st.State != CtlDegraded || st.ConsecutiveFailures != 1 || st.FailingSince == nil || !st.FailingSince.Equal(failStart) || !strings.Contains(st.LastError, "503") || !st.LastOK.Equal(fixedNow) {
		t.Fatalf("first 503: %+v", st)
	}
	// 4m59s of failures: still degraded, no alert.
	st = tick(ControllerAlertAfter - time.Second)
	if st.State != CtlDegraded || strings.Contains(logBuf.String(), "ALERT") {
		t.Fatalf("before the alert window: %+v log %q", st, logBuf.String())
	}
	// The controller goes away entirely: a transport error, at 5m.
	code.Store(-1)
	st = tick(time.Second)
	if st.State != CtlUnreachable || st.ConsecutiveFailures != 3 || !st.FailingSince.Equal(failStart) {
		t.Fatalf("at the alert window: %+v", st)
	}
	tick(time.Minute)
	if n := strings.Count(logBuf.String(), "ALERT controller unreachable"); n != 1 {
		t.Fatalf("ALERT lines %d, want 1; log %q", n, logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "since "+failStart.UTC().Format(time.RFC3339)) {
		t.Errorf("alert does not name the outage start: %q", logBuf.String())
	}

	// A 4xx is the controller answering: the outage ends, but the host's
	// heartbeat was rejected, so the state is refused with the error kept.
	code.Store(403)
	st = tick(time.Minute)
	if st.State != CtlRefused || st.FailingSince != nil || st.ConsecutiveFailures != 0 || !strings.Contains(st.LastError, "403") || !st.LastOK.Equal(clock) {
		t.Fatalf("after a 403: %+v", st)
	}
	code.Store(204)
	if st = tick(time.Second); st.State != CtlOK || st.LastError != "" {
		t.Fatalf("accepted after a refusal: %+v", st)
	}
	if n := strings.Count(logBuf.String(), "controller reachable again after"); n != 1 {
		t.Errorf("recovery lines %d, want 1; log %q", n, logBuf.String())
	}

	// A short blip after recovery is degraded, never a second alert.
	code.Store(502)
	st = tick(time.Second)
	if st.State != CtlDegraded || st.ConsecutiveFailures != 1 || strings.Count(logBuf.String(), "ALERT") != 1 {
		t.Fatalf("blip after recovery: %+v", st)
	}
}

// TestControllerWatchSustainedRefusal: a controller that keeps answering 403
// (node-5 after a registry rename) leaves the unit healthy, so the
// agent itself times the refusal run: refused_since and consecutive_refusals
// in controller.json, exactly one ALERT line once the run reaches
// ControllerAlertAfter, a run that survives an outage in its middle, and one
// line when a post is accepted again.
func TestControllerWatchSustainedRefusal(t *testing.T) {
	var code atomic.Int32
	code.Store(403)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := int(code.Load())
		if c == 403 {
			http.Error(w, `{"error":"node studio-host-5 is not host workstation-alpha: name mismatch (host workstation-alpha is registry name workstation-alpha)"}`, c)
			return
		}
		w.WriteHeader(c)
	}))
	defer srv.Close()

	clock := fixedNow
	var logBuf bytes.Buffer
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	a.Client = &Client{BaseURL: srv.URL}
	a.Now = func() time.Time { return clock }
	a.Log = &logBuf
	if err := os.WriteFile(a.LoadavgPath, []byte("0.5 0.4 0.3 1/2 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tick := func(step time.Duration) ControllerStatus {
		t.Helper()
		clock = clock.Add(step)
		_, _ = a.TickHeartbeat(context.Background())
		b, err := os.ReadFile(filepath.Join(a.StateDir, "controller.json"))
		if err != nil {
			t.Fatal(err)
		}
		var st ControllerStatus
		if err := json.Unmarshal(b, &st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	const alert = "ALERT controller refuses this host's heartbeats"

	st := tick(0)
	start := clock
	if st.State != CtlRefused || st.RefusedSince == nil || !st.RefusedSince.Equal(start) || st.ConsecutiveRefusals != 1 || st.FailingSince != nil {
		t.Fatalf("first refusal: %+v", st)
	}
	// 4m59s of refusals: timed, not yet an alert.
	st = tick(ControllerAlertAfter - time.Second)
	if st.ConsecutiveRefusals != 2 || !st.RefusedSince.Equal(start) || strings.Contains(logBuf.String(), "ALERT") {
		t.Fatalf("before the alert window: %+v log %q", st, logBuf.String())
	}
	// An outage in the middle of the run is degraded and does not restart it.
	code.Store(503)
	st = tick(time.Second)
	if st.State != CtlDegraded || st.RefusedSince == nil || !st.RefusedSince.Equal(start) || st.ConsecutiveRefusals != 2 {
		t.Fatalf("outage inside a refusal run: %+v", st)
	}
	code.Store(403)
	st = tick(time.Second)
	if st.State != CtlRefused || st.ConsecutiveRefusals != 3 || !st.RefusedSince.Equal(start) {
		t.Fatalf("refused again after the outage: %+v", st)
	}
	log := logBuf.String()
	if n := strings.Count(log, alert); n != 1 {
		t.Fatalf("refusal ALERT lines %d, want 1; log %q", n, log)
	}
	for _, want := range []string{"3 posts refused", "since " + start.UTC().Format(time.RFC3339), "name mismatch", "studio-host-5"} {
		if !strings.Contains(log, want) {
			t.Errorf("refusal alert lacks %q: %q", want, log)
		}
	}
	// Hours more of refusals: still one line.
	for i := 0; i < 5; i++ {
		tick(time.Hour)
	}
	if n := strings.Count(logBuf.String(), alert); n != 1 {
		t.Fatalf("refusal ALERT lines %d after 5 more hours, want 1", n)
	}

	code.Store(204)
	st = tick(time.Second)
	if st.State != CtlOK || st.RefusedSince != nil || st.ConsecutiveRefusals != 0 || st.LastError != "" {
		t.Fatalf("accepted after the run: %+v", st)
	}
	if n := strings.Count(logBuf.String(), "controller accepts this host's heartbeats again after"); n != 1 {
		t.Fatalf("acceptance lines %d, want 1; log %q", n, logBuf.String())
	}

	// A short refusal after that is a new run: timed from its own start, no
	// second alert, and no acceptance line when it ends before the window.
	code.Store(403)
	st = tick(time.Minute)
	if st.ConsecutiveRefusals != 1 || !st.RefusedSince.Equal(clock) {
		t.Fatalf("new refusal run: %+v", st)
	}
	code.Store(204)
	tick(time.Second)
	if strings.Count(logBuf.String(), alert) != 1 || strings.Count(logBuf.String(), "controller accepts this host's heartbeats again after") != 1 {
		t.Fatalf("a short refusal run must log nothing: %q", logBuf.String())
	}
}

// TestControllerWatchSkippedWithoutPost: a heartbeat that is not posted
// (unknown units) says nothing about the controller, and an agent with no
// Client never writes controller.json.
func TestControllerWatchSkippedWithoutPost(t *testing.T) {
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	_, _ = a.TickHeartbeat(context.Background())
	if _, err := os.Stat(filepath.Join(a.StateDir, "controller.json")); !os.IsNotExist(err) {
		t.Fatalf("local-only agent wrote controller.json: %v", err)
	}
	if !controllerAnswered(nil) || !controllerAnswered(&HTTPStatusError{Code: 404}) || controllerAnswered(&HTTPStatusError{Code: 500}) || controllerAnswered(os.ErrDeadlineExceeded) {
		t.Fatal("controllerAnswered classification")
	}
}
