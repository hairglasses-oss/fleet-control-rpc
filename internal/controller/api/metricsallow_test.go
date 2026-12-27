package api

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

// countingWhois wraps a Whois and counts calls and the addresses it saw.
type countingWhois struct {
	inner Whois
	n     atomic.Int64
}

func (c *countingWhois) Whois(ctx context.Context, remote string) (Node, error) {
	c.n.Add(1)
	return c.inner.Whois(ctx, remote)
}

const (
	podAddr = "192.0.2.5:51234"
	lanAddr = "198.51.100.5:51234"
)

// metricsRig is a real-store rig whose Whois counts calls and whose
// /metrics allowlist is the k3s pod range.
func metricsRig(t *testing.T, cidrs string) (*rig, *countingWhois) {
	t.Helper()
	r, _ := realStoreRig(t, &fakeLauncher{})
	cw := &countingWhois{inner: whoisTable}
	r.srv.Whois = cw
	allow, err := ParseMetricsCIDRs(cidrs)
	if err != nil {
		t.Fatal(err)
	}
	r.srv.MetricsAllow = allow
	r.h = r.srv.Handler()
	return r, cw
}

func TestMetricsAllowAdmitsPodScrapeWithoutWhois(t *testing.T) {
	r, cw := metricsRig(t, "192.0.2.0/24")
	for _, m := range []string{"GET", "HEAD"} {
		w := r.do(m, "/metrics", podAddr, nil)
		if w.Code != 200 {
			t.Fatalf("%s /metrics from pod: %d %s", m, w.Code, w.Body.String())
		}
		if m == "GET" && !strings.Contains(w.Body.String(), "fleet_placements{state=") {
			t.Fatalf("no metrics body: %q", w.Body.String())
		}
	}
	// A query string does not change the path.
	if w := r.do("GET", "/metrics?x=1", podAddr, nil); w.Code != 200 {
		t.Fatalf("query: %d", w.Code)
	}
	if n := cw.n.Load(); n != 0 {
		t.Fatalf("whois called %d times for admitted scrapes", n)
	}
	for _, l := range r.logs {
		if strings.Contains(l, "whois") {
			t.Fatalf("admitted scrape logged a whois failure: %q", l)
		}
	}
}

func TestMetricsAllowAdmitsNothingElse(t *testing.T) {
	r, cw := metricsRig(t, "192.0.2.0/24")
	cases := []struct {
		name, method, path, remote string
	}{
		{"other route", "GET", "/v1/hosts", podAddr},
		{"healthz", "GET", "/v1/healthz", podAddr},
		{"accounting sessions", "GET", "/v1/accounting/sessions", podAddr},
		{"POST metrics", "POST", "/metrics", podAddr},
		{"PUT metrics", "PUT", "/metrics", podAddr},
		{"outside the list", "GET", "/metrics", lanAddr},
		{"trailing segment", "GET", "/metrics/x", podAddr},
		{"trailing slash", "GET", "/metrics/", podAddr},
		{"double slash", "GET", "//metrics", podAddr},
		{"v1 prefix", "GET", "/v1/metrics", podAddr},
		{"no port", "GET", "/metrics", "198.51.100.5"},
		{"garbage addr", "GET", "/metrics", "not-an-ip:1"},
	}
	for _, tc := range cases {
		before := cw.n.Load()
		w := r.do(tc.method, tc.path, tc.remote, nil)
		if w.Code != 403 {
			t.Errorf("%s: %s %s from %s = %d, want 403", tc.name, tc.method, tc.path, tc.remote, w.Code)
		}
		if cw.n.Load() != before+1 {
			t.Errorf("%s: whois not consulted", tc.name)
		}
	}
	// A tailnet node still reaches /metrics through whois, as before.
	if w := r.do("GET", "/metrics", addrNode2, nil); w.Code != 200 {
		t.Errorf("tailnet scrape: %d", w.Code)
	}
}

func TestMetricsAllowEmptyListIsToday(t *testing.T) {
	r, cw := metricsRig(t, "")
	if w := r.do("GET", "/metrics", podAddr, nil); w.Code != 403 {
		t.Fatalf("empty list admitted a pod scrape: %d", w.Code)
	}
	if cw.n.Load() != 1 {
		t.Fatalf("whois calls = %d, want 1", cw.n.Load())
	}
	if len(r.logs) != 1 || !strings.Contains(r.logs[0], "whois 192.0.2.5") {
		t.Fatalf("logs %q", r.logs)
	}
	if w := r.do("GET", "/metrics", addrNode2, nil); w.Code != 200 {
		t.Fatalf("tailnet scrape: %d", w.Code)
	}
}

func TestMetricsAllowKeepsFlagGate(t *testing.T) {
	r, cw := metricsRig(t, "192.0.2.0/24")
	r.srv.Flag = func() bool { return false }
	if w := r.do("GET", "/metrics", podAddr, nil); w.Code != 503 {
		t.Fatalf("flag off: %d", w.Code)
	}
	if cw.n.Load() != 0 {
		t.Fatal("whois called with flag off")
	}
}

func TestMetricsAllowIgnoresForwardingHeaders(t *testing.T) {
	r, _ := metricsRig(t, "192.0.2.0/24")
	// RemoteAddr is outside the list; a spoofed header must not matter.
	w := r.do("GET", "/metrics", lanAddr, nil)
	if w.Code != 403 {
		t.Fatalf("%d", w.Code)
	}
}

func TestParseMetricsCIDRs(t *testing.T) {
	good := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"   ", 0},
		{"192.0.2.0/24", 1},
		{" 192.0.2.0/24 , 198.51.100.0/24 ", 2},
		{"192.0.2.5/32", 1},
		{"192.0.2.7/24", 1}, // host bits are masked
	}
	for _, tc := range good {
		got, err := ParseMetricsCIDRs(tc.in)
		if err != nil || len(got) != tc.want {
			t.Errorf("%q: %v %v", tc.in, got, err)
		}
	}
	if got, _ := ParseMetricsCIDRs("192.0.2.7/24"); got[0].String() != "192.0.2.0/24" {
		t.Errorf("not masked: %v", got)
	}
	bad := []string{
		"banana",
		"192.0.2.0",
		"192.0.2.0/33",
		"192.0.2.0/24,",
		",192.0.2.0/24",
		"192.0.2.0/24,,198.51.100.0/24",
		"192.0.2.0/24;198.51.100.0/24",
		"fd7a:115c:a1e0::/48",
		"::1/128",
		"192.0.2.0/24,fd00::/8",
		"0.0.0.0/0",
		"::ffff:192.0.2.0/120",
	}
	for _, in := range bad {
		if got, err := ParseMetricsCIDRs(in); err == nil {
			t.Errorf("%q accepted as %v", in, got)
		}
	}
}
