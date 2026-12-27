package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	TelemetrySchema        = "fleet.controller.telemetry.v1"
	DefaultOTLPServiceName = "fleet-controller"
	maxBufferedSpans       = 256
)

type TelemetryOptions struct {
	ServiceName  string
	Host         string
	OTLPEndpoint string
	HTTPClient   *http.Client
	Now          func() time.Time
}

type SpanRecord struct {
	TraceID           string  `json:"trace_id"`
	SpanID            string  `json:"span_id"`
	ParentSpanID      string  `json:"parent_span_id,omitempty"`
	Name              string  `json:"name"`
	Method            string  `json:"method,omitempty"`
	Route             string  `json:"route,omitempty"`
	StatusCode        int     `json:"status_code,omitempty"`
	StartTimeUnixNano int64   `json:"start_time_unix_nano"`
	EndTimeUnixNano   int64   `json:"end_time_unix_nano"`
	DurationMs        float64 `json:"duration_ms"`
	Error             bool    `json:"error"`
}

type HealthSnapshot struct {
	Schema                  string           `json:"schema"`
	ServiceName             string           `json:"service_name"`
	Host                    string           `json:"host"`
	Healthy                 bool             `json:"healthy"`
	Status                  string           `json:"status"`
	UptimeSeconds           float64          `json:"uptime_seconds"`
	RequestsTotal           int64            `json:"requests_total"`
	RequestsInflight        int64            `json:"requests_inflight"`
	Status2xxTotal          int64            `json:"status_2xx_total"`
	Status4xxTotal          int64            `json:"status_4xx_total"`
	Status5xxTotal          int64            `json:"status_5xx_total"`
	LatencyMsTotal          float64          `json:"latency_ms_total"`
	TicksTotal              int64            `json:"ticks_total"`
	TickErrorsTotal         int64            `json:"tick_errors_total"`
	LastTickUnix            int64            `json:"last_tick_unix"`
	PlacementsAcceptedTotal int64            `json:"placements_accepted_total"`
	PlacementsDeclinedTotal int64            `json:"placements_declined_total"`
	LeaseExpiriesTotal      int64            `json:"lease_expiries_total"`
	HostsOfflineEventsTotal int64            `json:"hosts_offline_events_total"`
	JobExitsTotal           int64            `json:"job_exits_total"`
	JobExitFailuresTotal    int64            `json:"job_exit_failures_total"`
	OTELMetricsExportsTotal int64            `json:"otel_metrics_exports_total"`
	OTELTracesExportsTotal  int64            `json:"otel_traces_exports_total"`
	OTELExportErrorsTotal   int64            `json:"otel_export_errors_total"`
	RouteCounts             map[string]int64 `json:"route_counts"`
}

type Telemetry struct {
	serviceName  string
	host         string
	otlpEndpoint string
	client       *http.Client
	now          func() time.Time
	startedAt    time.Time

	requestsTotal           atomic.Int64
	requestsInflight        atomic.Int64
	status2xxTotal          atomic.Int64
	status4xxTotal          atomic.Int64
	status5xxTotal          atomic.Int64
	latencyMicrosTotal      atomic.Int64
	ticksTotal              atomic.Int64
	tickErrorsTotal         atomic.Int64
	lastTickUnix            atomic.Int64
	placementsAcceptedTotal atomic.Int64
	placementsDeclinedTotal atomic.Int64
	leaseExpiriesTotal      atomic.Int64
	hostsOfflineEventsTotal atomic.Int64
	jobExitsTotal           atomic.Int64
	jobExitFailuresTotal    atomic.Int64
	otelMetricsExportsTotal atomic.Int64
	otelTracesExportsTotal  atomic.Int64
	otelExportErrorsTotal   atomic.Int64

	mu          sync.Mutex
	routeCounts map[string]int64
	spans       []SpanRecord
	exportSpans []SpanRecord
}

func NewTelemetry(opts TelemetryOptions) *Telemetry {
	svc := strings.TrimSpace(opts.ServiceName)
	if svc == "" {
		svc = DefaultOTLPServiceName
	}
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = "studio-host"
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	return &Telemetry{
		serviceName:  svc,
		host:         host,
		otlpEndpoint: strings.TrimRight(strings.TrimSpace(opts.OTLPEndpoint), "/"),
		client:       hc,
		now:          nowFn,
		startedAt:    nowFn(),
		routeCounts:  make(map[string]int64),
	}
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		ns := uint64(time.Now().UnixNano())
		for i := range buf {
			buf[i] = byte(ns >> ((i % 8) * 8))
		}
	}
	return hex.EncodeToString(buf)
}

func parseTraceParent(header string) (traceID, parentSpanID string) {
	parts := strings.Split(strings.TrimSpace(header), "-")
	if len(parts) != 4 {
		return "", ""
	}
	if len(parts[1]) != 32 || len(parts[2]) != 16 {
		return "", ""
	}
	if _, err := hex.DecodeString(parts[1]); err != nil {
		return "", ""
	}
	if _, err := hex.DecodeString(parts[2]); err != nil {
		return "", ""
	}
	if parts[1] == strings.Repeat("0", 32) || parts[2] == strings.Repeat("0", 16) {
		return "", ""
	}
	return strings.ToLower(parts[1]), strings.ToLower(parts[2])
}

func normalizeRoute(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return "/"
	}
	switch {
	case strings.HasPrefix(p, "/v1/hosts/"):
		parts := strings.Split(strings.Trim(p, "/"), "/")
		if len(parts) >= 4 {
			return "/v1/hosts/:hid/" + parts[3]
		}
		return "/v1/hosts/:hid"
	case strings.HasPrefix(p, "/v1/placements/"):
		parts := strings.Split(strings.Trim(p, "/"), "/")
		if len(parts) >= 4 {
			return "/v1/placements/:id/" + parts[3]
		}
		return "/v1/placements/:id"
	default:
		return p
	}
}

func (t *Telemetry) RecordRequest(method, path string, statusCode int, dur time.Duration, traceParent string) SpanRecord {
	if dur < 0 {
		dur = 0
	}
	end := t.now()
	start := end.Add(-dur)
	route := normalizeRoute(path)
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == "" {
		m = "GET"
	}

	t.requestsTotal.Add(1)
	t.latencyMicrosTotal.Add(dur.Microseconds())
	switch {
	case statusCode >= 200 && statusCode < 300:
		t.status2xxTotal.Add(1)
	case statusCode >= 400 && statusCode < 500:
		t.status4xxTotal.Add(1)
	case statusCode >= 500:
		t.status5xxTotal.Add(1)
	}

	traceID, parentID := parseTraceParent(traceParent)
	if traceID == "" {
		traceID = randomHex(16)
	}
	spanID := randomHex(8)
	span := SpanRecord{
		TraceID:           traceID,
		SpanID:            spanID,
		ParentSpanID:      parentID,
		Name:              m + " " + route,
		Method:            m,
		Route:             route,
		StatusCode:        statusCode,
		StartTimeUnixNano: start.UnixNano(),
		EndTimeUnixNano:   end.UnixNano(),
		DurationMs:        float64(dur.Microseconds()) / 1000.0,
		Error:             statusCode >= 500,
	}

	key := m + " " + route
	t.mu.Lock()
	t.routeCounts[key]++
	if len(t.spans) >= maxBufferedSpans {
		t.spans = append(t.spans[1:], span)
	} else {
		t.spans = append(t.spans, span)
	}
	if len(t.exportSpans) >= maxBufferedSpans {
		t.exportSpans = append(t.exportSpans[1:], span)
	} else {
		t.exportSpans = append(t.exportSpans, span)
	}
	t.mu.Unlock()
	return span
}

func (t *Telemetry) RecordTick(err error) {
	t.ticksTotal.Add(1)
	t.lastTickUnix.Store(t.now().Unix())
	if err != nil {
		t.tickErrorsTotal.Add(1)
	}
}

func (t *Telemetry) RecordPlacementDecision(accepted bool) {
	if accepted {
		t.placementsAcceptedTotal.Add(1)
	} else {
		t.placementsDeclinedTotal.Add(1)
	}
}

func (t *Telemetry) RecordLeaseExpiries(count int) {
	if count > 0 {
		t.leaseExpiriesTotal.Add(int64(count))
	}
}

func (t *Telemetry) RecordHostsOffline(count int) {
	if count > 0 {
		t.hostsOfflineEventsTotal.Add(int64(count))
	}
}

func (t *Telemetry) RecordJobExit(exitCode int) {
	t.jobExitsTotal.Add(1)
	if exitCode != 0 {
		t.jobExitFailuresTotal.Add(1)
	}
}

func (t *Telemetry) RecentSpans() []SpanRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]SpanRecord, len(t.spans))
	copy(out, t.spans)
	return out
}

func (t *Telemetry) Snapshot() HealthSnapshot {
	now := t.now()
	uptime := now.Sub(t.startedAt).Seconds()
	if uptime < 0 || math.IsNaN(uptime) || math.IsInf(uptime, 0) {
		uptime = 0
	}
	t.mu.Lock()
	routes := make(map[string]int64, len(t.routeCounts))
	for k, v := range t.routeCounts {
		routes[k] = v
	}
	t.mu.Unlock()

	tickErrs := t.tickErrorsTotal.Load()
	s5xx := t.status5xxTotal.Load()
	reqTotal := t.requestsTotal.Load()
	healthy := true
	status := "ok"
	if reqTotal > 0 && s5xx == reqTotal {
		healthy = false
		status = "degraded"
	} else if tickErrs > 0 && tickErrs == t.ticksTotal.Load() {
		healthy = false
		status = "degraded"
	}

	return HealthSnapshot{
		Schema:                  TelemetrySchema,
		ServiceName:             t.serviceName,
		Host:                    t.host,
		Healthy:                 healthy,
		Status:                  status,
		UptimeSeconds:           uptime,
		RequestsTotal:           reqTotal,
		RequestsInflight:        t.requestsInflight.Load(),
		Status2xxTotal:          t.status2xxTotal.Load(),
		Status4xxTotal:          t.status4xxTotal.Load(),
		Status5xxTotal:          s5xx,
		LatencyMsTotal:          float64(t.latencyMicrosTotal.Load()) / 1000.0,
		TicksTotal:              t.ticksTotal.Load(),
		TickErrorsTotal:         tickErrs,
		LastTickUnix:            t.lastTickUnix.Load(),
		PlacementsAcceptedTotal: t.placementsAcceptedTotal.Load(),
		PlacementsDeclinedTotal: t.placementsDeclinedTotal.Load(),
		LeaseExpiriesTotal:      t.leaseExpiriesTotal.Load(),
		HostsOfflineEventsTotal: t.hostsOfflineEventsTotal.Load(),
		JobExitsTotal:           t.jobExitsTotal.Load(),
		JobExitFailuresTotal:    t.jobExitFailuresTotal.Load(),
		OTELMetricsExportsTotal: t.otelMetricsExportsTotal.Load(),
		OTELTracesExportsTotal:  t.otelTracesExportsTotal.Load(),
		OTELExportErrorsTotal:   t.otelExportErrorsTotal.Load(),
		RouteCounts:             routes,
	}
}

func (t *Telemetry) WritePrometheus(w io.Writer) error {
	s := t.Snapshot()
	var b strings.Builder
	metric := func(name, kind, help string) {
		fmt.Fprintf(&b, "\x23 HELP %s %s\n\x23 TYPE %s %s\n", name, help, name, kind)
	}
	healthyVal := 0
	if s.Healthy {
		healthyVal = 1
	}
	metric("fleet_controller_healthy", "gauge", "Controller health status (1 = ok, 0 = degraded).")
	fmt.Fprintf(&b, "fleet_controller_healthy %d\n", healthyVal)
	metric("fleet_controller_uptime_seconds", "gauge", "Controller process uptime in seconds.")
	fmt.Fprintf(&b, "fleet_controller_uptime_seconds %.6f\n", s.UptimeSeconds)
	metric("fleet_controller_http_requests_total", "counter", "Controller HTTP requests by status class.")
	fmt.Fprintf(&b, "fleet_controller_http_requests_total{class=\"2xx\"} %d\n", s.Status2xxTotal)
	fmt.Fprintf(&b, "fleet_controller_http_requests_total{class=\"4xx\"} %d\n", s.Status4xxTotal)
	fmt.Fprintf(&b, "fleet_controller_http_requests_total{class=\"5xx\"} %d\n", s.Status5xxTotal)
	metric("fleet_controller_http_requests_inflight", "gauge", "Controller HTTP requests currently in flight.")
	fmt.Fprintf(&b, "fleet_controller_http_requests_inflight %d\n", s.RequestsInflight)
	metric("fleet_controller_http_latency_ms_total", "counter", "Cumulative HTTP request latency in milliseconds.")
	fmt.Fprintf(&b, "fleet_controller_http_latency_ms_total %.3f\n", s.LatencyMsTotal)

	routeKeys := make([]string, 0, len(s.RouteCounts))
	for k := range s.RouteCounts {
		routeKeys = append(routeKeys, k)
	}
	sort.Strings(routeKeys)
	metric("fleet_controller_route_requests_total", "counter", "Controller HTTP requests by normalized route.")
	for _, k := range routeKeys {
		fmt.Fprintf(&b, "fleet_controller_route_requests_total{route=%q} %d\n", k, s.RouteCounts[k])
	}

	metric("fleet_controller_ticks_total", "counter", "Controller background ticker passes by outcome.")
	fmt.Fprintf(&b, "fleet_controller_ticks_total{outcome=\"ok\"} %d\n", s.TicksTotal-s.TickErrorsTotal)
	fmt.Fprintf(&b, "fleet_controller_ticks_total{outcome=\"error\"} %d\n", s.TickErrorsTotal)
	metric("fleet_controller_last_tick_timestamp_seconds", "gauge", "Unix timestamp of last controller tick pass.")
	fmt.Fprintf(&b, "fleet_controller_last_tick_timestamp_seconds %d\n", s.LastTickUnix)
	metric("fleet_controller_placement_decisions_total", "counter", "Controller placement decisions by verdict.")
	fmt.Fprintf(&b, "fleet_controller_placement_decisions_total{verdict=\"accepted\"} %d\n", s.PlacementsAcceptedTotal)
	fmt.Fprintf(&b, "fleet_controller_placement_decisions_total{verdict=\"declined\"} %d\n", s.PlacementsDeclinedTotal)
	metric("fleet_controller_lease_expiries_observed_total", "counter", "Lease expiries observed by controller ticker.")
	fmt.Fprintf(&b, "fleet_controller_lease_expiries_observed_total %d\n", s.LeaseExpiriesTotal)
	metric("fleet_controller_hosts_offline_events_total", "counter", "Host offline transitions observed by controller ticker.")
	fmt.Fprintf(&b, "fleet_controller_hosts_offline_events_total %d\n", s.HostsOfflineEventsTotal)
	metric("fleet_controller_job_exits_total", "counter", "Settled job exit receipts processed by outcome.")
	fmt.Fprintf(&b, "fleet_controller_job_exits_total{outcome=\"ok\"} %d\n", s.JobExitsTotal-s.JobExitFailuresTotal)
	fmt.Fprintf(&b, "fleet_controller_job_exits_total{outcome=\"failed\"} %d\n", s.JobExitFailuresTotal)
	metric("fleet_controller_otel_exports_total", "counter", "OTLP HTTP export attempts by signal and outcome.")
	fmt.Fprintf(&b, "fleet_controller_otel_exports_total{signal=\"metrics\"} %d\n", s.OTELMetricsExportsTotal)
	fmt.Fprintf(&b, "fleet_controller_otel_exports_total{signal=\"traces\"} %d\n", s.OTELTracesExportsTotal)
	fmt.Fprintf(&b, "fleet_controller_otel_exports_total{signal=\"errors\"} %d\n", s.OTELExportErrorsTotal)
	_, err := io.WriteString(w, b.String())
	return err
}

func (t *Telemetry) buildOTLPMetricsPayload(s HealthSnapshot, now time.Time) ([]byte, error) {
	tsNano := fmt.Sprintf("%d", now.UnixNano())
	startNano := fmt.Sprintf("%d", t.startedAt.UnixNano())
	healthyVal := int64(0)
	if s.Healthy {
		healthyVal = 1
	}
	gaugeInt := func(name string, val int64) map[string]any {
		return map[string]any{
			"name": name,
			"gauge": map[string]any{
				"dataPoints": []map[string]any{
					{
						"timeUnixNano": tsNano,
						"asInt":        fmt.Sprintf("%d", val),
					},
				},
			},
		}
	}
	counterInt := func(name string, val int64) map[string]any {
		return map[string]any{
			"name": name,
			"sum": map[string]any{
				"aggregationTemporality": 2,
				"isMonotonic":            true,
				"dataPoints": []map[string]any{
					{
						"startTimeUnixNano": startNano,
						"timeUnixNano":      tsNano,
						"asInt":             fmt.Sprintf("%d", val),
					},
				},
			},
		}
	}
	payload := map[string]any{
		"resourceMetrics": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						{"key": "service.name", "value": map[string]any{"stringValue": s.ServiceName}},
						{"key": "fleet.host", "value": map[string]any{"stringValue": s.Host}},
						{"key": "schema", "value": map[string]any{"stringValue": TelemetrySchema}},
					},
				},
				"scopeMetrics": []map[string]any{
					{
						"scope": map[string]any{"name": s.ServiceName},
						"metrics": []map[string]any{
							gaugeInt("fleet_controller_healthy", healthyVal),
							counterInt("fleet_controller_requests_total", s.RequestsTotal),
							counterInt("fleet_controller_ticks_total", s.TicksTotal),
							counterInt("fleet_controller_placements_accepted_total", s.PlacementsAcceptedTotal),
							counterInt("fleet_controller_placements_declined_total", s.PlacementsDeclinedTotal),
							counterInt("fleet_controller_lease_expiries_observed_total", s.LeaseExpiriesTotal),
							counterInt("fleet_controller_hosts_offline_events_total", s.HostsOfflineEventsTotal),
							counterInt("fleet_controller_job_exits_total", s.JobExitsTotal),
						},
					},
				},
			},
		},
	}
	return json.Marshal(payload)
}

func (t *Telemetry) buildOTLPTracesPayload(spans []SpanRecord) ([]byte, error) {
	otlpSpans := make([]map[string]any, 0, len(spans))
	for _, sp := range spans {
		statusCode := 1
		if sp.Error {
			statusCode = 2
		}
		item := map[string]any{
			"traceId":           sp.TraceID,
			"spanId":            sp.SpanID,
			"name":              sp.Name,
			"kind":              2,
			"startTimeUnixNano": fmt.Sprintf("%d", sp.StartTimeUnixNano),
			"endTimeUnixNano":   fmt.Sprintf("%d", sp.EndTimeUnixNano),
			"attributes": []map[string]any{
				{"key": "http.method", "value": map[string]any{"stringValue": sp.Method}},
				{"key": "http.route", "value": map[string]any{"stringValue": sp.Route}},
				{"key": "http.status_code", "value": map[string]any{"intValue": fmt.Sprintf("%d", sp.StatusCode)}},
			},
			"status": map[string]any{"code": statusCode},
		}
		if sp.ParentSpanID != "" {
			item["parentSpanId"] = sp.ParentSpanID
		}
		otlpSpans = append(otlpSpans, item)
	}
	payload := map[string]any{
		"resourceSpans": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						{"key": "service.name", "value": map[string]any{"stringValue": t.serviceName}},
						{"key": "fleet.host", "value": map[string]any{"stringValue": t.host}},
					},
				},
				"scopeSpans": []map[string]any{
					{
						"scope": map[string]any{"name": t.serviceName},
						"spans": otlpSpans,
					},
				},
			},
		},
	}
	return json.Marshal(payload)
}

func (t *Telemetry) postOTLP(ctx context.Context, path string, body []byte) error {
	url := t.otlpEndpoint
	if !strings.HasPrefix(url, "http:\x2f\x2f") && !strings.HasPrefix(url, "https:\x2f\x2f") {
		url = "http:\x2f\x2f" + url
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("otlp %s returned status %d", path, resp.StatusCode)
	}
	return nil
}

func (t *Telemetry) ExportOTLP(ctx context.Context) error {
	if t.otlpEndpoint == "" {
		return nil
	}
	snap := t.Snapshot()
	mb, err := t.buildOTLPMetricsPayload(snap, t.now())
	if err != nil {
		t.otelExportErrorsTotal.Add(1)
		return err
	}
	var errs []error
	if err := t.postOTLP(ctx, "/v1/metrics", mb); err != nil {
		t.otelExportErrorsTotal.Add(1)
		errs = append(errs, err)
	} else {
		t.otelMetricsExportsTotal.Add(1)
	}

	t.mu.Lock()
	pending := t.exportSpans
	t.exportSpans = nil
	t.mu.Unlock()

	if len(pending) > 0 {
		tb, err := t.buildOTLPTracesPayload(pending)
		if err != nil {
			t.otelExportErrorsTotal.Add(1)
			errs = append(errs, err)
		} else if err := t.postOTLP(ctx, "/v1/traces", tb); err != nil {
			t.otelExportErrorsTotal.Add(1)
			errs = append(errs, err)
		} else {
			t.otelTracesExportsTotal.Add(1)
		}
	}
	return errors.Join(errs...)
}

func (t *Telemetry) RunExporter(ctx context.Context, interval time.Duration) {
	if t.otlpEndpoint == "" || interval <= 0 {
		return
	}
	tk := time.NewTicker(interval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			_ = t.ExportOTLP(ctx)
		}
	}
}

type statusCapturingWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	buf         *bytes.Buffer
}

func (w *statusCapturingWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	if w.buf == nil {
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *statusCapturingWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.buf != nil {
		return w.buf.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

func (t *Telemetry) WrapHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := t.now()
		t.requestsInflight.Add(1)
		defer t.requestsInflight.Add(-1)

		if r.URL.Path == "/v1/telemetry" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusMethodNotAllowed)
				_, _ = w.Write([]byte(`{"error":"method not allowed"}` + "\n"))
				t.RecordRequest(r.Method, r.URL.Path, http.StatusMethodNotAllowed, t.now().Sub(start), r.Header.Get("Traceparent"))
				return
			}
			span := t.RecordRequest(r.Method, r.URL.Path, http.StatusOK, t.now().Sub(start), r.Header.Get("Traceparent"))
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Traceparent", fmt.Sprintf("00-%s-%s-01", span.TraceID, span.SpanID))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(t.Snapshot())
			}
			return
		}

		isMetrics := r.URL.Path == "/metrics" && r.Method == http.MethodGet
		cw := &statusCapturingWriter{ResponseWriter: w, status: http.StatusOK}
		if isMetrics {
			cw.buf = &bytes.Buffer{}
		}
		next.ServeHTTP(cw, r)
		dur := t.now().Sub(start)
		span := t.RecordRequest(r.Method, r.URL.Path, cw.status, dur, r.Header.Get("Traceparent"))

		if isMetrics {
			w.Header().Set("Traceparent", fmt.Sprintf("00-%s-%s-01", span.TraceID, span.SpanID))
			w.WriteHeader(cw.status)
			_, _ = w.Write(cw.buf.Bytes())
			if cw.status == http.StatusOK {
				_ = t.WritePrometheus(w)
			}
		}
	})
}
