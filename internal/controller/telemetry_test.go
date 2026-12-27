package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTelemetryCountersAndHealthSnapshot(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	tel := NewTelemetry(TelemetryOptions{
		ServiceName: "fleet-controller",
		Host:        "node-1",
		Now:         func() time.Time { return now },
	})

	now = now.Add(15 * time.Second)
	sp := tel.RecordRequest("GET", "/v1/hosts/node-1/sessions", 200, 12*time.Millisecond, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if sp.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || sp.ParentSpanID != "00f067aa0ba902b7" {
		t.Fatalf("unexpected span trace propagation: %+v", sp)
	}
	if sp.Route != "/v1/hosts/:hid/sessions" {
		t.Fatalf("route = %q, want /v1/hosts/:hid/sessions", sp.Route)
	}

	tel.RecordRequest("POST", "/v1/run", 409, 25*time.Millisecond, "")
	tel.RecordTick(nil)
	tel.RecordPlacementDecision(true)
	tel.RecordPlacementDecision(false)
	tel.RecordLeaseExpiries(3)
	tel.RecordHostsOffline(1)
	tel.RecordJobExit(0)
	tel.RecordJobExit(2)

	snap := tel.Snapshot()
	if !snap.Healthy || snap.Status != "ok" {
		t.Fatalf("snapshot health = %v (%s), want healthy ok", snap.Healthy, snap.Status)
	}
	if snap.UptimeSeconds != 15 {
		t.Fatalf("uptime = %v, want 15", snap.UptimeSeconds)
	}
	if snap.RequestsTotal != 2 || snap.Status2xxTotal != 1 || snap.Status4xxTotal != 1 || snap.Status5xxTotal != 0 {
		t.Fatalf("unexpected request counters: %+v", snap)
	}
	if snap.TicksTotal != 1 || snap.TickErrorsTotal != 0 || snap.LastTickUnix != now.Unix() {
		t.Fatalf("unexpected tick counters: %+v", snap)
	}
	if snap.PlacementsAcceptedTotal != 1 || snap.PlacementsDeclinedTotal != 1 {
		t.Fatalf("unexpected placement counters: %+v", snap)
	}
	if snap.LeaseExpiriesTotal != 3 || snap.HostsOfflineEventsTotal != 1 {
		t.Fatalf("unexpected expiry/offline counters: %+v", snap)
	}
	if snap.JobExitsTotal != 2 || snap.JobExitFailuresTotal != 1 {
		t.Fatalf("unexpected job exit counters: %+v", snap)
	}
	if snap.RouteCounts["GET /v1/hosts/:hid/sessions"] != 1 || snap.RouteCounts["POST /v1/run"] != 1 {
		t.Fatalf("unexpected route counts: %+v", snap.RouteCounts)
	}

	var prom bytes.Buffer
	if err := tel.WritePrometheus(&prom); err != nil {
		t.Fatal(err)
	}
	out := prom.String()
	for _, want := range []string{
		"fleet_controller_healthy 1",
		`fleet_controller_http_requests_total{class="2xx"} 1`,
		`fleet_controller_http_requests_total{class="4xx"} 1`,
		`fleet_controller_placement_decisions_total{verdict="accepted"} 1`,
		`fleet_controller_placement_decisions_total{verdict="declined"} 1`,
		"fleet_controller_lease_expiries_observed_total 3",
		"fleet_controller_hosts_offline_events_total 1",
		`fleet_controller_job_exits_total{outcome="ok"} 1`,
		`fleet_controller_job_exits_total{outcome="failed"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prometheus output missing %q:\n%s", want, out)
		}
	}
}

func TestTelemetryDegradedHealthAndNegativeControl(t *testing.T) {
	tel := NewTelemetry(TelemetryOptions{Host: "node-1"})
	tel.RecordTick(errors.New("db locked"))
	snap := tel.Snapshot()
	if snap.Healthy || snap.Status != "degraded" {
		t.Fatalf("all-error ticks must mark telemetry degraded, got %+v", snap)
	}
}

func TestTelemetryOTLPExportAndWrapHandler(t *testing.T) {
	var mu sync.Mutex
	paths := map[string]string{}
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths[r.URL.Path] = string(b)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	tel := NewTelemetry(TelemetryOptions{
		ServiceName:  "fleet-controller",
		Host:         "node-1",
		OTLPEndpoint: collector.URL,
	})

	inner := http.NewServeMux()
	inner.HandleFunc("/v1/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	inner.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("\x23 TYPE fleet_hosts gauge\nfleet_hosts 6\n"))
	})
	h := tel.WrapHandler(inner)

	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/v1/healthz", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rec1.Code)
	}

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/v1/telemetry", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("telemetry status = %d", rec2.Code)
	}
	var gotSnap HealthSnapshot
	if err := json.Unmarshal(rec2.Body.Bytes(), &gotSnap); err != nil {
		t.Fatal(err)
	}
	if gotSnap.Schema != TelemetrySchema || gotSnap.RequestsTotal < 2 {
		t.Fatalf("unexpected telemetry response: %+v", gotSnap)
	}

	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/telemetry", nil))
	if rec3.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /v1/telemetry status = %d, want 405", rec3.Code)
	}

	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec4.Body.String(), "fleet_hosts 6") || !strings.Contains(rec4.Body.String(), "fleet_controller_http_requests_total") {
		t.Fatalf("combined /metrics output missing controller telemetry:\n%s", rec4.Body.String())
	}

	if err := tel.ExportOTLP(context.Background()); err != nil {
		t.Fatalf("ExportOTLP error: %v", err)
	}
	mu.Lock()
	mBody := paths["/v1/metrics"]
	tBody := paths["/v1/traces"]
	mu.Unlock()
	if !strings.Contains(mBody, "fleet_controller_requests_total") || !strings.Contains(tBody, "/v1/healthz") {
		t.Fatalf("unexpected OTLP bodies: metrics=%s traces=%s", mBody, tBody)
	}
	after := tel.Snapshot()
	if after.OTELMetricsExportsTotal != 1 || after.OTELTracesExportsTotal != 1 || after.OTELExportErrorsTotal != 0 {
		t.Fatalf("unexpected OTLP export counters: %+v", after)
	}
}
