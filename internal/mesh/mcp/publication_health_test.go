package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

func TestStatusPublicationMissingSourceStaysUnknown(t *testing.T) {
	m := statusMesh(t, map[string]string{"node-1": statusRelay{host: "node-1", rev: revA, mod: "false"}.serve(t)})
	rep := m.RelayStatus(context.Background(), "")
	r := row(t, rep, "node-1")
	if rep.Verdict != StatusConverged || r.Publication != nil || r.Scan != nil {
		t.Fatalf("%+v", r)
	}
	if !strings.Contains(rep.Note, "running revisions only") {
		t.Fatal(rep.Note)
	}
}

func TestRemoteHealthUsesReceiptClockNotProbeStart(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		name, want string
		offset     time.Duration
	}{
		{"latency plus allowed skew", "success", 7 * time.Second},
		{"expiry during response", "stale", -44 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var elapsed atomic.Int64
			at := start.Add(tc.offset)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/healthz":
					// Advance the injected observer by four seconds without sleeping.
					elapsed.Store(4)
					_ = json.NewEncoder(w).Encode(map[string]any{"host": "node-1", "publication": relay.PublicationHealth{State: "success", Configured: true, LastAttempt: &at, LastSuccess: &at, LastSource: &at, LastHTTP: 204, StaleAfterS: 45}, "scan": relay.ScanHealth{State: "success", ObservedAt: at}})
				case "/metrics":
					w.Write([]byte("fleet_mesh_build_info{revision=\"" + revA + "\",modified=\"false\"} 1\n"))
				case "/v1/sessions":
					w.Write([]byte("{}"))
				}
			}))
			defer srv.Close()
			m := statusMesh(t, map[string]string{"node-1": strings.TrimPrefix(srv.URL, "http://")})
			m.Now = func() time.Time { return start.Add(time.Duration(elapsed.Load()) * time.Second) }
			rep := m.RelayStatus(context.Background(), "")
			r := row(t, rep, "node-1")
			if !rep.ObservedAt.Equal(start) || r.Publication == nil || r.Scan == nil || r.Publication.State != tc.want || r.Scan.State != tc.want {
				t.Fatalf("report=%+v row=%+v", rep, r)
			}
		})
	}
}

func TestRemotePublicationValidatesEvidenceWithoutMutatingSource(t *testing.T) {
	now := time.Now()
	valid := relay.PublicationHealth{State: "success", Configured: true, LastAttempt: &now, LastSuccess: &now, LastSource: &now, LastHTTP: 204, StaleAfterS: 45, TimeoutS: 10}
	for _, tc := range []struct {
		name, want string
		alter      func(*relay.PublicationHealth)
	}{
		{"valid", "success", func(*relay.PublicationHealth) {}},
		{"source absent", "unknown", func(p *relay.PublicationHealth) { p.LastSource = nil }},
		{"success absent", "unknown", func(p *relay.PublicationHealth) { p.LastSuccess = nil }},
		{"attempt absent", "unknown", func(p *relay.PublicationHealth) { p.LastAttempt = nil }},
		{"unconfigured", "unknown", func(p *relay.PublicationHealth) { p.Configured = false }},
		{"invalid HTTP", "unknown", func(p *relay.PublicationHealth) { p.LastHTTP = 403 }},
		{"invalid window", "unknown", func(p *relay.PublicationHealth) { p.StaleAfterS = -1 }},
		{"overflow window", "unknown", func(p *relay.PublicationHealth) { p.StaleAfterS = 1<<63 - 1 }},
		{"old source", "stale", func(p *relay.PublicationHealth) { v := now.Add(-time.Hour); p.LastSource = &v }},
		{"old attempt and acceptance", "stale", func(p *relay.PublicationHealth) {
			v := now.Add(-time.Hour)
			p.LastAttempt = &v
			p.LastSuccess = &v
			p.LastSource = &v
		}},
		{"future source", "unknown", func(p *relay.PublicationHealth) { v := now.Add(time.Hour); p.LastSource = &v }},
		{"future acceptance", "unknown", func(p *relay.PublicationHealth) { v := now.Add(time.Hour); p.LastSuccess = &v }},
		{"small skew", "success", func(p *relay.PublicationHealth) {
			v := now.Add(time.Second)
			p.LastAttempt = &v
			p.LastSuccess = &v
			p.LastSource = &v
		}},
		{"inverted attempt", "unknown", func(p *relay.PublicationHealth) { v := now.Add(-10 * time.Second); p.LastSuccess = &v }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := valid
			tc.alter(&p)
			before, _ := json.Marshal(p)
			got := safePublication(&p, now)
			if got.State != tc.want {
				t.Fatalf("got%+v want%s", got, tc.want)
			}
			after, _ := json.Marshal(p)
			if string(before) != string(after) {
				t.Fatal("source mutated")
			}
		})
	}
	if safePublication(nil, now) != nil {
		t.Fatal("missing source fabricated")
	}
}

func TestRemoteScanValidatesFreshnessCountsAndIssues(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, want string
		observed   time.Time
		count      int
		window     int64
		issues     []relay.ScanIssue
	}{
		{name: "valid", want: "success", observed: now, window: 45},
		{name: "missing", want: "unknown", window: 45},
		{name: "future", want: "unknown", observed: now.Add(time.Hour), window: 45},
		{name: "old", want: "stale", observed: now.Add(-time.Hour), window: 45},
		{name: "negative", want: "unknown", observed: now, count: -1, window: 45},
		{name: "missing window", want: "unknown", observed: now},
		{name: "overflow window", want: "unknown", observed: now, window: 1<<63 - 1},
		{name: "issue", want: "partial", observed: now, window: 45, issues: []relay.ScanIssue{{Provider: "native", Phase: "binding_metadata", Code: "metadata_malformed"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := relay.ScanHealth{State: "success", ObservedAt: tc.observed, ProcessOnly: tc.count, Issues: tc.issues}
			before, _ := json.Marshal(s)
			h := safeScan(&s, now, tc.window)
			if h.State != tc.want {
				t.Fatalf("got%+v want%s", h, tc.want)
			}
			after, _ := json.Marshal(s)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("mutated")
			}
		})
	}
	if safeScan(nil, now, 45) != nil {
		t.Fatal("missing scan fabricated")
	}
}

func TestStatusCarriesSafeNativeDiagnosticNotRawRemoteText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"host": "node-1", "publication": relay.PublicationHealth{State: "unconfigured", RetryOwner: "secret prompt"}, "scan": relay.ScanHealth{State: "partial", Issues: []relay.ScanIssue{{Provider: "native", Phase: "binding_metadata", Code: "metadata_stale_or_wrong_owner_host"}, {Provider: "secret", Phase: "prompt", Code: "--token=secret"}}, ProcessOnly: 2}})
		case "/metrics":
			w.Write([]byte("fleet_mesh_build_info{revision=\"" + revA + "\",modified=\"false\"} 1\n"))
		case "/v1/sessions":
			w.Write([]byte("{}"))
		}
	}))
	defer srv.Close()
	m := statusMesh(t, map[string]string{"node-1": strings.TrimPrefix(srv.URL, "http://")})
	r := row(t, m.RelayStatus(context.Background(), ""), "node-1")
	if r.Publication == nil || r.Publication.State != "unconfigured" || r.Scan == nil || r.Scan.ProcessOnly != 2 {
		t.Fatalf("%+v", r)
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "secret") {
		t.Fatal(string(b))
	}
	if r.Scan.Issues[1].Code != "source_unavailable" {
		t.Fatal(r.Scan.Issues)
	}
}

func TestStatusIncludesRequestErrorsAndPreservesOlderRelays(t *testing.T) {
	for _, modern := range []bool{false, true} {
		t.Run(map[bool]string{false: "older", true: "request-error"}[modern], func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/healthz":
					w.Write([]byte(`{"host":"node-1"}`))
				case "/metrics":
					w.Write([]byte("fleet_mesh_build_info{revision=\"" + revA + "\",modified=\"false\"} 1\nfleet_mesh_publish_total{result=\"http_error\"} 0\nfleet_mesh_publish_total{result=\"transport_error\"} 0\n"))
					if modern {
						w.Write([]byte("fleet_mesh_publish_total{result=\"request_error\"} 1\n"))
					}
				case "/v1/sessions":
					w.Write([]byte("{}"))
				}
			}))
			defer srv.Close()
			m := statusMesh(t, map[string]string{"node-1": strings.TrimPrefix(srv.URL, "http://")})
			r := row(t, m.RelayStatus(context.Background(), ""), "node-1")
			want := int64(0)
			if modern {
				want = 1
			}
			if r.PublishErrors == nil || *r.PublishErrors != want {
				t.Fatalf("errors=%v want%d", r.PublishErrors, want)
			}
		})
	}
}
