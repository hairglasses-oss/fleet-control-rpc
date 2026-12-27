package relay

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

func publicationRelay(t *testing.T, target string) *Relay {
	t.Helper()
	r, err := New(Config{Host: "fixture", Listen: "127.0.0.1:7420", ReplyDir: t.TempDir(),
		DevLoopback: true, FCPURL: target}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPublicationHealthStates(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, target, result, want string
		http                       int
		source, success            time.Time
	}{
		{name: "disabled", want: "unconfigured"},
		{name: "never", target: "http://fixture", want: "never_attempted"},
		{name: "success", target: "http://fixture", result: "ok", source: now, success: now, want: "success"},
		{name: "old source newly uploaded", target: "http://fixture", result: "ok", source: now.Add(-time.Hour), success: now, want: "stale"},
		{name: "old acceptance", target: "http://fixture", result: "ok", source: now, success: now.Add(-time.Hour), want: "stale"},
		{name: "refused", target: "http://fixture", result: "http_error", http: 403, want: "refused"},
		{name: "unauthenticated", target: "http://fixture", result: "http_error", http: 401, want: "refused"},
		{name: "server error", target: "http://fixture", result: "http_error", http: 503, want: "failed"},
		{name: "transport", target: "http://fixture", result: "transport_error", want: "failed"},
		{name: "invalid request", target: "http://fixture", result: "request_error", want: "failed"},
		{name: "no source timestamp", target: "http://fixture", result: "ok", success: now, want: "unknown"},
		{name: "future source", target: "http://fixture", result: "ok", source: now.Add(time.Hour), success: now, want: "unknown"},
		{name: "future acceptance", target: "http://fixture", result: "ok", source: now, success: now.Add(time.Hour), want: "unknown"},
		{name: "missing acceptance", target: "http://fixture", result: "ok", source: now, want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := publicationRelay(t, tc.target)
			if tc.result != "" {
				r.metrics.startPublish(now, tc.source)
				r.metrics.publishResponse(tc.http)
				r.metrics.countPublish(tc.result, tc.success)
			}
			if h := r.PublicationHealth(now); h.State != tc.want {
				t.Fatalf("got %+v want %s", h, tc.want)
			}
		})
	}
}

func TestScanCountsAGYProcessEvidenceWithoutQualifyingIdentity(t *testing.T) {
	now := time.Now()
	rep := discover.Report{ObservedAt: now, Sessions: []discover.Session{
		{Tool: discover.ToolAgy, PID: 123, ProcStart: "456"},
		{Tool: discover.ToolAgy, PID: 124},
		{Tool: discover.ToolClaude, PID: 125, ProcStart: "456"},
		{Tool: discover.ToolAgy, ProcessID: "agy-process", PID: 126, ProcStart: "456"},
		{Tool: discover.ToolAgy, IdentitySource: "native_owner_pid_start", PID: 127, ProcStart: "456", MailboxEnabled: true},
	}}
	before, _ := json.Marshal(rep)
	h := DiagnoseScan(rep, now, time.Minute)
	if h.ProcessOnly != 2 || h.NativeQualified != 1 || h.MailboxConsenting != 1 {
		t.Fatalf("%+v", h)
	}
	after, _ := json.Marshal(rep)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("identity/consent mutated")
	}
}

func TestPublicationFailuresAreBoundedAndDoNotRetryMessages(t *testing.T) {
	var calls atomic.Int64
	fcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer fcp.Close()
	r := publicationRelay(t, fcp.URL)
	r.publish(context.Background(), discover.Report{ObservedAt: time.Now()})
	if calls.Load() != 1 || r.PublicationHealth(time.Now()).State != "refused" {
		t.Fatal("refusal not a single attempt")
	}
	// A separate advertisement tick may retry an idempotent PUT; this does not
	// call Forward, mailbox delivery, or enqueue any message.
	r.publish(context.Background(), discover.Report{ObservedAt: time.Now()})
	if calls.Load() != 2 {
		t.Fatalf("calls=%d", calls.Load())
	}
	if r.client.Timeout != 10*time.Second {
		t.Fatal("publisher lost bounded HTTP client")
	}
	r.cfg.FCPURL = ""
	r.publish(context.Background(), discover.Report{})
	if calls.Load() != 2 || r.PublicationHealth(time.Now()).State != "unconfigured" {
		t.Fatal("disabled publisher attempted")
	}
}

func TestPublicationTimeoutAndInvalidTargetAreExplicit(t *testing.T) {
	fcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-req.Context().Done():
		case <-time.After(100 * time.Millisecond):
		}
	}))
	defer fcp.Close()
	r := publicationRelay(t, fcp.URL)
	r.client.Timeout = 10 * time.Millisecond
	r.publish(context.Background(), discover.Report{ObservedAt: time.Now()})
	if got := r.PublicationHealth(time.Now()).State; got != "failed" {
		t.Fatalf("timeout %s", got)
	}
	r.cfg.FCPURL = ":invalid"
	r.publish(context.Background(), discover.Report{ObservedAt: time.Now()})
	if got := r.PublicationHealth(time.Now()).State; got != "failed" {
		t.Fatalf("invalid URL %s", got)
	}
}

func TestScanDiagnosticRedactsAndPreservesIdentityDecisions(t *testing.T) {
	now := time.Now()
	rep := discover.Report{ObservedAt: now, Errors: []string{"provider binding metadata stale or wrong owner/host", "secret fixture prompt --token=never-print"}, Sessions: []discover.Session{
		{Tool: "codex", ProcessID: "process-only", IdentitySource: "process_only; logical_thread_unknown", MailboxEnabled: false},
		{Tool: "cline", ProcessID: "qualified", IdentitySource: "native_owner_pid_start", MailboxEnabled: true},
	}}
	before, _ := json.Marshal(rep)
	h := DiagnoseScan(rep, now, time.Minute)
	if h.State != "partial" || h.ProcessOnly != 1 || h.NativeQualified != 1 || h.MailboxConsenting != 1 {
		t.Fatalf("%+v", h)
	}
	if h.Issues[0].Code != "metadata_stale_or_wrong_owner_host" || h.Issues[1].Code != "source_unavailable" {
		t.Fatalf("%+v", h.Issues)
	}
	b, _ := json.Marshal(h)
	if strings.Contains(string(b), "secret") || strings.Contains(string(b), "never-print") {
		t.Fatal("raw error leak")
	}
	after, _ := json.Marshal(rep)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("report or decisions mutated")
	}
	if DiagnoseScan(rep, now.Add(time.Hour), time.Minute).State != "stale" {
		t.Fatal("old scan not stale")
	}
	if DiagnoseScan(discover.Report{}, now, time.Minute).State != "unknown" {
		t.Fatal("missing scan claimed healthy")
	}
}

func TestHealthAndMetricsExposeRedactedPublicationAndScan(t *testing.T) {
	r := publicationRelay(t, "")
	r.disc = func(context.Context) (discover.Report, []discover.Local) {
		return discover.Report{ObservedAt: time.Now(), Errors: []string{"native binding evidence expired or invalid", "raw-secret"}, Sessions: []discover.Session{{Tool: "cline", Inbox: "none"}}}, nil
	}
	r.Rescan(context.Background())
	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "raw-secret") {
		t.Fatal(w.Body.String())
	}
	var h struct {
		Publication PublicationHealth
		Scan        ScanHealth
	}
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h.Publication.State != "unconfigured" || h.Scan.State != "partial" {
		t.Fatalf("%+v", h)
	}
	var b strings.Builder
	if err := r.WriteMetrics(&b, time.Now()); err != nil {
		t.Fatal(err)
	}
	wantLine(t, b.String(), `fleet_mesh_publish_configured 0`)
	wantLine(t, b.String(), `fleet_mesh_publish_state{state="unconfigured"} 1`)
	wantLine(t, b.String(), `fleet_mesh_sessions{tool="cline",inbox="none"} 1`)
}

func TestSafeScanIssueClassifiesTmuxUnavailable(t *testing.T) {
	now := time.Now()
	rep := discover.Report{
		ObservedAt: now,
		Errors: []string{
			"tmux: no live server among 1 socket(s) (codex pane targets UNKNOWN)",
			"unrecognized raw diagnostic",
		},
	}
	h := DiagnoseScan(rep, now, time.Minute)
	if len(h.Issues) != 2 {
		t.Fatalf("issues = %+v", h.Issues)
	}
	if h.Issues[0].Provider != "tmux" || h.Issues[0].Phase != "pane_qualification" || h.Issues[0].Code != "tmux_unavailable" {
		t.Fatalf("tmux issue = %+v", h.Issues[0])
	}
	if h.Issues[1].Provider != "unknown" || h.Issues[1].Phase != "discovery" || h.Issues[1].Code != "source_unavailable" {
		t.Fatalf("fallback issue = %+v", h.Issues[1])
	}
}
