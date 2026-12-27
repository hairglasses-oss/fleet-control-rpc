package accounting

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestMetricsBoundedVocabulary(t *testing.T) {
	m := Metrics{Placements: map[string]int64{"RUNNING": 3, "unbounded-state": 200}, LeaseExpiries: 9, BudgetBreaches: 2, UnknownCosts: 4}
	rate := 2.75
	for i := 0; i < 1000; i++ {
		m.Sessions = append(m.Sessions, SessionMetric{PlacementID: fmt.Sprint("SECRET-session-", i), USDHour: &rate})
		m.Seats = append(m.Seats, SeatMetric{CPU: fmt.Sprint(i), Mem: "l", GPU: "cuda:24", Host: "alwayson", Net: "relay", Used: 1, Total: 2})
	}
	m.Sessions[0].USDHour = nil
	var b bytes.Buffer
	if err := WritePrometheus(&b, m); err != nil {
		t.Fatal(err)
	}
	text := b.String()
	if strings.Count(text, "fleet_session_usd_per_hour{session_slot=") != SessionSlots || strings.Contains(text, `session_slot="64"`) {
		t.Fatal("unbounded sessions")
	}
	for _, bad := range []string{"SECRET", "unbounded-state", "cuda:24"} {
		if strings.Contains(text, bad) {
			t.Fatalf("unbounded label %s", bad)
		}
	}
	for _, want := range []string{`fleet_session_usd_per_hour{session_slot="0"} NaN`, "fleet_session_slots_omitted 936", `fleet_placements{state="RUNNING"} 3`, "fleet_lease_expiries_total 9", "fleet_budget_breaches 2", `net_class="relay"} 2000`} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s", want)
		}
	}
}

// TestHostsByNetClass: a lan host is lan, not unknown, and fleet_hosts counts
// each host once per (host_class, net_class), zero pairs included.
func TestHostsByNetClass(t *testing.T) {
	m := Metrics{Seats: []SeatMetric{
		{Host: "alwayson", Net: "lan", Total: 4},
		{Host: "alwayson", Net: "relay", Total: 4},
		{Host: "alwayson", Net: "relay", Total: 2},
		{Host: "mobile", Net: "direct"},
		{Host: "alwayson", Net: "carrier-pigeon"},
	}}
	var b bytes.Buffer
	if err := WritePrometheus(&b, m); err != nil {
		t.Fatal(err)
	}
	text := b.String()
	for _, want := range []string{
		`fleet_hosts{host_class="alwayson",net_class="lan"} 1`,
		`fleet_hosts{host_class="alwayson",net_class="relay"} 2`,
		`fleet_hosts{host_class="alwayson",net_class="direct"} 0`,
		`fleet_hosts{host_class="mobile",net_class="direct"} 1`,
		`fleet_hosts{host_class="alwayson",net_class="unknown"} 1`,
		`fleet_hosts{host_class="unknown",net_class="unknown"} 0`,
		`net_class="lan"} 4`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s in\n%s", want, text)
		}
	}
	if n := strings.Count(text, "fleet_hosts{"); n != 12 {
		t.Fatalf("fleet_hosts series = %d, want 12 (3 host x 4 net classes)", n)
	}
	if strings.Contains(text, "carrier-pigeon") {
		t.Fatal("unbounded net label")
	}
}

// TestIperf3ByHostClass: fresh counts every class (zero included); mbps_min is
// the lowest fresh sample per class and absent, never 0, for a class with none.
func TestIperf3ByHostClass(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	m := Metrics{Seats: []SeatMetric{
		{Host: "alwayson", Net: "lan", Iperf3Mbps: f(940.5)},
		{Host: "alwayson", Net: "direct", Iperf3Mbps: f(6.25)},
		{Host: "alwayson", Net: "relay"},
		{Host: "mobile", Net: "direct"},
		{Host: "carrier-pigeon", Iperf3Mbps: f(0)},
	}}
	var b bytes.Buffer
	if err := WritePrometheus(&b, m); err != nil {
		t.Fatal(err)
	}
	text := b.String()
	for _, want := range []string{
		`fleet_net_iperf3_fresh{host_class="alwayson"} 2`,
		`fleet_net_iperf3_fresh{host_class="mobile"} 0`,
		`fleet_net_iperf3_fresh{host_class="unknown"} 0`,
		`fleet_net_iperf3_mbps_min{host_class="alwayson"} 6.25`,
		"# TYPE fleet_net_iperf3_mbps_min gauge",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s in:\n%s", want, text)
		}
	}
	for _, bad := range []string{`fleet_net_iperf3_mbps_min{host_class="mobile"}`, `fleet_net_iperf3_mbps_min{host_class="unknown"}`, "carrier-pigeon"} {
		if strings.Contains(text, bad) {
			t.Fatalf("unexpected %s", bad)
		}
	}
}

// TestHostCountsWritten: the five count-only host gauges emit every state of
// each closed vocabulary (zero included), NaN for a missing floor, and a label
// set of exactly {state}.
func TestHostCountsWritten(t *testing.T) {
	floor := 42.25
	for _, c := range []struct {
		name string
		in   HostCounts
		want []string
	}{
		{"zero value", HostCounts{}, []string{
			`fleet_hosts_deploy{state="current"} 0`, `fleet_hosts_deploy{state="behind"} 0`, `fleet_hosts_deploy{state="unknown"} 0`,
			`fleet_relay_hosts{state="ok"} 0`, `fleet_relay_hosts{state="error"} 0`, `fleet_relay_hosts{state="never"} 0`, `fleet_relay_hosts{state="not_applicable"} 0`,
			`fleet_relay_revisions_distinct 0`, `fleet_iperf3_floor_mbps_min NaN`,
			`fleet_iperf3_paths{state="fresh"} 0`, `fleet_iperf3_paths{state="stale"} 0`, `fleet_iperf3_paths{state="below_floor"} 0`,
		}},
		{"filled, plus a state outside the vocabulary", HostCounts{
			Deploy: map[string]int64{"current": 3, "behind": 1, "bogus-host-text": 9}, RelayHosts: map[string]int64{"ok": 2, "never": 1, "not_applicable": 3},
			RelayRevs: 2, Iperf3Floor: &floor, Iperf3Paths: map[string]int64{"fresh": 4, "below_floor": 1},
		}, []string{
			`fleet_hosts_deploy{state="current"} 3`, `fleet_hosts_deploy{state="behind"} 1`, `fleet_hosts_deploy{state="unknown"} 0`,
			`fleet_relay_hosts{state="ok"} 2`, `fleet_relay_hosts{state="error"} 0`, `fleet_relay_hosts{state="never"} 1`, `fleet_relay_hosts{state="not_applicable"} 3`,
			`fleet_relay_revisions_distinct 2`, `fleet_iperf3_floor_mbps_min 42.25`,
			`fleet_iperf3_paths{state="fresh"} 4`, `fleet_iperf3_paths{state="stale"} 0`, `fleet_iperf3_paths{state="below_floor"} 1`,
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var b strings.Builder
			if err := WritePrometheus(&b, Metrics{Hosts: c.in}); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, l := range strings.Split(b.String(), "\n") {
				for _, f := range []string{"fleet_hosts_deploy", "fleet_relay_hosts", "fleet_relay_revisions_distinct", "fleet_iperf3_floor_mbps_min", "fleet_iperf3_paths"} {
					if strings.HasPrefix(l, f+" ") || strings.HasPrefix(l, f+"{") {
						got = append(got, l)
					}
				}
			}
			if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
			if strings.Contains(b.String(), "bogus") {
				t.Fatal("unbounded text leaked")
			}
		})
	}
}
