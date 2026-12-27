package relay

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// The parser must read back what this build's own WriteMetrics writes: every
// series name the status verb depends on is present and has the label it needs.
func TestParseMetricsRoundTrip(t *testing.T) {
	cfg := Config{Host: "node-1", Listen: "198.51.100.1:7420", AllowNodes: []string{"node-2"}, ReplyDir: t.TempDir(), RegistryDir: t.TempDir()}
	r, err := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.metrics.countPublish("ok", now)
	r.metrics.countPublish("http_error", now)
	var b bytes.Buffer
	if err := r.WriteMetrics(&b, now); err != nil {
		t.Fatal(err)
	}
	samples, err := ParseMetrics(&b)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		name   string
		labels map[string]string
		value  float64
	}{
		{"fleet_mesh_publish_total", map[string]string{"result": "ok"}, 1},
		{"fleet_mesh_publish_total", map[string]string{"result": "http_error"}, 1},
		{"fleet_mesh_publish_total", map[string]string{"result": "transport_error"}, 0},
		{"fleet_mesh_publish_last_success_timestamp_seconds", nil, float64(now.Unix())},
		{"fleet_mesh_sessions_inbound", map[string]string{"inbound": "accept"}, 0},
		{"fleet_mesh_sessions_inbound", map[string]string{"inbound": "unknown"}, 0},
		{"fleet_mesh_scan_errors", nil, 0},
		{"fleet_mesh_build_info", nil, 1},
	} {
		s, ok := FindSample(samples, want.name, want.labels)
		if !ok {
			t.Errorf("%s%v: no sample", want.name, want.labels)
			continue
		}
		if s.Value != want.value {
			t.Errorf("%s%v = %v, want %v", want.name, want.labels, s.Value, want.value)
		}
	}
	bi, _ := FindSample(samples, "fleet_mesh_build_info", nil)
	if bi.Labels["revision"] == "" || bi.Labels["modified"] == "" {
		t.Errorf("build_info labels %v: revision and modified must both be present", bi.Labels)
	}
	if _, ok := FindSample(samples, "fleet_mesh_uptime_seconds", nil); !ok {
		t.Error("no uptime sample")
	}
}

func TestParseMetricsTolerant(t *testing.T) {
	text := strings.Join([]string{
		"# HELP x y",
		"",
		"plain 3",
		`quoted{a="b,c}",d="e\"f"} 4.5 1700000000`,
		`broken{a="b" 1`,
		`novalue{a="b"}`,
		`notanumber{a="b"} x`,
		"{} 1",
		`longer_plain 7`,
	}, "\n")
	samples, err := ParseMetrics(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 3 {
		t.Fatalf("%d samples, want 3: %+v", len(samples), samples)
	}
	q, ok := FindSample(samples, "quoted", map[string]string{"a": "b,c}"})
	if !ok || q.Labels["d"] != `e"f` || q.Value != 4.5 {
		t.Errorf("quoted sample: %+v ok=%v", q, ok)
	}
	if _, ok := FindSample(samples, "plain", map[string]string{"a": "b"}); ok {
		t.Error("a label filter matched a sample with no labels")
	}
	if s, _ := FindSample(samples, "longer_plain", nil); s.Value != 7 {
		t.Errorf("longer_plain = %v", s.Value)
	}
}
