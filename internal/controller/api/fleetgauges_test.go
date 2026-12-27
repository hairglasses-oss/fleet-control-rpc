package api

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/relayrev"
)

// gaugeStore serves /metrics from the fake store: empty accounting metrics and
// a per-host iperf3 floor.
type gaugeStore struct {
	*fakeStore
	floors map[string]model.Iperf3FloorStat
}

func (g *gaugeStore) AccountingMetrics(context.Context, time.Time) (accounting.Metrics, error) {
	return accounting.Metrics{Placements: map[string]int64{}}, nil
}

func (g *gaugeStore) Iperf3Floor(_ context.Context, hid, _ string, _ time.Time) (model.Iperf3FloorStat, error) {
	return g.floors[hid], nil
}

func gaugeRig(t *testing.T, snaps []model.HostSnapshot, floors map[string]model.Iperf3FloorStat) *rig {
	t.Helper()
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = snaps
	r.srv.Store = &gaugeStore{fakeStore: r.store, floors: floors}
	return r
}

func gHost(hid, tag string) model.HostSnapshot {
	return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: tag, State: model.HostActive}}
}

func gDeploy(hid string, d *model.DeployObservation) model.HostSnapshot {
	s := gHost(hid, model.TagAgentHost)
	s.Host.Deploy = d
	return s
}

func gIperf(hid string, age time.Duration, mbps float64) model.HostSnapshot {
	s := gHost(hid, model.TagAgentHost)
	s.Host.Iperf3 = &model.Iperf3Sample{Peer: "peer-" + hid, Mbps: mbps, At: t0.Add(-age)}
	return s
}

func counts(t *testing.T, r *rig) accounting.HostCounts {
	t.Helper()
	c, err := r.srv.hostCounts(context.Background(), t0)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestHostCountsDeploy(t *testing.T) {
	newest := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	fresh := t0.Add(-5 * time.Minute)
	obs := func(sha string, committed time.Time, observed time.Time) *model.DeployObservation {
		return &model.DeployObservation{State: "observed", Sha: sha, CommittedAt: &committed, ObservedAt: observed}
	}
	for _, c := range []struct {
		name  string
		snaps []model.HostSnapshot
		want  map[string]int64
	}{
		{"no hosts: every state at 0", nil, map[string]int64{"current": 0, "behind": 0, "unknown": 0}},
		{"mixed", []model.HostSnapshot{
			gDeploy("a", obs(dShaA, newest, fresh)),
			gDeploy("b", obs(dShaB, newest.Add(-time.Hour), fresh)),
			gDeploy("c", obs(dShaC, newest.Add(time.Hour), t0.Add(-30*time.Minute))), // stale: unknown, not the reference
			gDeploy("d", nil),
			gDeploy("e", &model.DeployObservation{State: "error", ObservedAt: fresh}),
			gHost("excluded-is-still-counted-laptop-1", model.TagMobile),
		}, map[string]int64{"current": 1, "behind": 1, "unknown": 4}},
		{
			"all current",
			[]model.HostSnapshot{gDeploy("a", obs(dShaA, newest, fresh)), gDeploy("b", obs(dShaA, newest, fresh))},
			map[string]int64{"current": 2, "behind": 0, "unknown": 0},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := counts(t, gaugeRig(t, c.snaps, nil)).Deploy
			for _, s := range accounting.DeployStates {
				if got[s] != c.want[s] {
					t.Errorf("deploy[%s] = %d, want %d (all %v)", s, got[s], c.want[s], got)
				}
			}
			if len(got) > len(accounting.DeployStates) {
				t.Errorf("state outside the vocabulary: %v", got)
			}
		})
	}
}

func TestHostCountsRelay(t *testing.T) {
	ok := func(rev string, age time.Duration) relayrev.Observation {
		return relayrev.Observation{Revision: rev, ObservedAt: t0.Add(-age)}
	}
	snaps := []model.HostSnapshot{
		gHost("node-1", model.TagAgentHost), gHost("node-2", model.TagAgentHost), gHost("node-3", model.TagAgentHost),
		gHost("node-4", model.TagAgentHost), gHost("node-5", model.TagAgentHost), gHost("node-6", model.TagAgentHost),
		gHost("node-7", model.TagAgentHost),
		gHost("laptop", model.TagMobile),      // not agent-host: not eligible
		gHost("laptop-1", model.TagAgentHost), // compiled-in exclusion: not eligible
	}
	for _, c := range []struct {
		name     string
		relay    RelayObserver
		want     map[string]int64
		wantDist int64
	}{
		{"no poller wired: all 0", nil, map[string]int64{"ok": 0, "error": 0, "never": 0}, 0},
		{"nothing polled yet", fakeRelay{}, map[string]int64{"ok": 0, "error": 0, "never": 7}, 0},
		{"mixed", fakeRelay{
			"node-1":   ok("rev-a", time.Minute),
			"node-2":   ok("rev-a", 2*time.Minute),                            // same revision: one
			"node-3":   ok("rev-b", 15*time.Minute),                           // edge still counts
			"node-4":   ok("rev-c", 15*time.Minute+time.Second),               // ok but too old for distinct
			"node-5":   {Revision: "rev-d", ObservedAt: t0, Error: "timeout"}, // failed: error, not distinct
			"node-6":   {ObservedAt: t0, Error: "unreachable"},
			"laptop-1": ok("rev-laptop-1", 0),
			"laptop":   ok("rev-laptop", 0),
		}, map[string]int64{"ok": 4, "error": 2, "never": 1}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := gaugeRig(t, snaps, nil)
			if c.relay != nil {
				r.srv.Relay = c.relay
			}
			got := counts(t, r)
			for _, s := range accounting.RelayHostStates {
				if got.RelayHosts[s] != c.want[s] {
					t.Errorf("relay_hosts[%s] = %d, want %d", s, got.RelayHosts[s], c.want[s])
				}
			}
			if got.RelayRevs != c.wantDist {
				t.Errorf("distinct = %d, want %d", got.RelayRevs, c.wantDist)
			}
		})
	}
}

func TestHostCountsIperf3(t *testing.T) {
	min := func(s []model.HostSnapshot, f map[string]model.Iperf3FloorStat) accounting.HostCounts {
		return counts(t, gaugeRig(t, s, f))
	}
	two := func(m float64) model.Iperf3FloorStat { return model.Iperf3FloorStat{Mbps: m, Samples: 2} }
	t.Run("floor NaN with no paths", func(t *testing.T) {
		if got := min(nil, nil); got.Iperf3Floor != nil {
			t.Fatalf("floor %v, want nil (NaN)", *got.Iperf3Floor)
		}
	})
	t.Run("floor NaN when every path has under 2 samples", func(t *testing.T) {
		got := min([]model.HostSnapshot{gIperf("a", time.Minute, 90)}, map[string]model.Iperf3FloorStat{"a": {Mbps: 1, Samples: 1}})
		if got.Iperf3Floor != nil {
			t.Fatalf("floor %v, want nil", *got.Iperf3Floor)
		}
	})
	t.Run("floor is the lowest of the paths with 2+ samples", func(t *testing.T) {
		got := min(
			[]model.HostSnapshot{gIperf("a", time.Minute, 900), gIperf("b", time.Minute, 900), gIperf("c", time.Minute, 900), gIperf("d", 5*time.Hour, 900), gHost("nosample", model.TagAgentHost)},
			map[string]model.Iperf3FloorStat{"a": two(310.5), "b": {Mbps: 0.5, Samples: 1}, "c": two(80), "d": two(120), "nosample": two(0.1)})
		if got.Iperf3Floor == nil || *got.Iperf3Floor != 80 {
			t.Fatalf("floor %+v, want 80", got.Iperf3Floor)
		}
	})
	t.Run("paths by state", func(t *testing.T) {
		got := min([]model.HostSnapshot{
			gIperf("fresh-fast", time.Minute, 940),
			gIperf("fresh-edge-slow", 2*time.Hour-time.Second, 49.99),
			gIperf("fresh-at-50", time.Minute, 50),
			gIperf("stale-edge", 2*time.Hour, 940),
			gIperf("stale-slow", 3*time.Hour, 5), // stale never counts below_floor
			gHost("nosample", model.TagAgentHost),
		}, nil)
		want := map[string]int64{"fresh": 3, "stale": 2, "below_floor": 1}
		for _, s := range accounting.Iperf3PathStates {
			if got.Iperf3Paths[s] != want[s] {
				t.Errorf("paths[%s] = %d, want %d", s, got.Iperf3Paths[s], want[s])
			}
		}
	})
	t.Run("no hosts: every state at 0", func(t *testing.T) {
		got := min(nil, nil)
		for _, s := range accounting.Iperf3PathStates {
			if got.Iperf3Paths[s] != 0 {
				t.Errorf("paths[%s] = %d", s, got.Iperf3Paths[s])
			}
		}
	})
}

var gaugeFamilies = []string{"fleet_hosts_deploy", "fleet_relay_hosts", "fleet_relay_revisions_distinct", "fleet_iperf3_floor_mbps_min", "fleet_iperf3_paths"}

func gaugeSnaps() []model.HostSnapshot {
	newest := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	cur := &model.DeployObservation{State: "observed", Sha: dShaA, CommittedAt: &newest, ObservedAt: t0.Add(-time.Minute)}
	old := newest.Add(-time.Hour)
	beh := &model.DeployObservation{State: "observed", Sha: dShaB, CommittedAt: &old, ObservedAt: t0.Add(-time.Minute)}
	a, b, c, d := gIperf("node-1", time.Minute, 20), gIperf("node-2", 3*time.Hour, 500), gHost("node-3", model.TagAgentHost), gHost("node-4", model.TagAgentHost)
	a.Host.Deploy, b.Host.Deploy, c.Host.Deploy = cur, beh, nil
	return []model.HostSnapshot{a, b, c, d}
}

func metricLines(body string, families ...string) []string {
	var out []string
	for _, l := range strings.Split(body, "\n") {
		for _, f := range families {
			if strings.HasPrefix(l, f+" ") || strings.HasPrefix(l, f+"{") {
				out = append(out, l)
			}
		}
	}
	return out
}

// TestHostGaugesMetricsExactLines: the five families on GET /metrics, line for line.
func TestHostGaugesMetricsExactLines(t *testing.T) {
	r := gaugeRig(t, gaugeSnaps(), map[string]model.Iperf3FloorStat{"node-1": {Mbps: 12.5, Samples: 3}, "node-2": {Mbps: 300, Samples: 2}})
	r.srv.Relay = fakeRelay{
		"node-1": {Revision: "12345678", ObservedAt: t0.Add(-time.Minute)},
		"node-2": {Revision: "9999aaaa", ObservedAt: t0.Add(-2 * time.Minute)},
		"node-3": {ObservedAt: t0, Error: "timeout"},
	}
	w := r.do("GET", "/metrics", addrNode2, nil)
	if w.Code != 200 {
		t.Fatalf("metrics %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	want := []string{
		`fleet_hosts_deploy{state="current"} 1`,
		`fleet_hosts_deploy{state="behind"} 1`,
		`fleet_hosts_deploy{state="unknown"} 2`,
		`fleet_relay_hosts{state="ok"} 2`,
		`fleet_relay_hosts{state="error"} 1`,
		`fleet_relay_hosts{state="never"} 1`,
		`fleet_relay_hosts{state="not_applicable"} 0`,
		`fleet_relay_revisions_distinct 2`,
		`fleet_iperf3_floor_mbps_min 12.5`,
		`fleet_iperf3_paths{state="fresh"} 1`,
		`fleet_iperf3_paths{state="stale"} 1`,
		`fleet_iperf3_paths{state="below_floor"} 1`,
	}
	if got := metricLines(body, gaugeFamilies...); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, f := range gaugeFamilies {
		if !strings.Contains(body, "# HELP "+f+" ") || !strings.Contains(body, "# TYPE "+f+" gauge\n") {
			t.Errorf("%s lacks HELP or TYPE gauge", f)
		}
	}
	// No path with two samples: NaN.
	r2 := gaugeRig(t, gaugeSnaps(), nil)
	if got := metricLines(r2.do("GET", "/metrics", addrNode2, nil).Body.String(), "fleet_iperf3_floor_mbps_min"); !reflect.DeepEqual(got, []string{"fleet_iperf3_floor_mbps_min NaN"}) {
		t.Fatalf("NaN case: %v", got)
	}
}

// TestHostGaugesOnlyStateLabel: the five families (12 series) carry no label but state, and
// no host, hid, peer or revision text, even though the inputs are full of them.
func TestHostGaugesOnlyStateLabel(t *testing.T) {
	r := gaugeRig(t, gaugeSnaps(), map[string]model.Iperf3FloorStat{"node-1": {Mbps: 12.5, Samples: 3}})
	r.srv.Relay = fakeRelay{"node-1": {Revision: "12345678", ObservedAt: t0}}
	body := r.do("GET", "/metrics", addrNode2, nil).Body.String()
	lines := metricLines(body, gaugeFamilies...)
	if len(lines) != 12 {
		t.Fatalf("%d series, want 12", len(lines))
	}
	for _, l := range lines {
		name, rest, _ := strings.Cut(l, " ")
		if i := strings.IndexByte(name, '{'); i >= 0 {
			lbl := name[i:]
			if !strings.HasPrefix(lbl, `{state="`) || !strings.HasSuffix(lbl, `"}`) || strings.Count(lbl, "=") != 1 || strings.Contains(lbl, ",") {
				t.Errorf("label other than state: %q", l)
			}
		}
		if rest == "" {
			t.Errorf("no value: %q", l)
		}
	}
	for _, leak := range []string{"node-1", "node-2", "node-3", "peer-", "12345678", dShaA, "timeout"} {
		if strings.Contains(strings.Join(lines, "\n"), leak) {
			t.Errorf("gauge lines leak %q", leak)
		}
	}
}

// TestHostCountsRelayNotApplicable: unenrolled agent-hosts count under
// not_applicable, never under error or never, even with a stale observation; a
// compiled-in exclusion and a non-agent-host are counted nowhere.
func TestHostCountsRelayNotApplicable(t *testing.T) {
	snaps := []model.HostSnapshot{
		gHost("node-1", model.TagAgentHost), gHost("node-2", model.TagAgentHost), gHost("node-3", model.TagAgentHost),
		gHost("node-4", model.TagAgentHost), gHost("node-5", model.TagAgentHost),
		gHost("laptop", model.TagMobile), gHost("laptop-1", model.TagAgentHost),
	}
	r := gaugeRig(t, snaps, nil)
	r.srv.Relay = fakeEnrolledRelay{
		fakeRelay: fakeRelay{
			"node-1": {Revision: "rev-a", ObservedAt: t0},
			"node-2": {ObservedAt: t0, Error: "unreachable"},
			"node-4": {Revision: "stale", ObservedAt: t0},
		},
		enrolled: map[string]bool{"node-1": true, "node-2": true, "node-3": true},
	}
	got := counts(t, r).RelayHosts
	want := map[string]int64{"ok": 1, "error": 1, "never": 1, "not_applicable": 2}
	for _, s := range accounting.RelayHostStates {
		if got[s] != want[s] {
			t.Errorf("relay_hosts[%s] = %d, want %d", s, got[s], want[s])
		}
	}
	for k := range got {
		if !slices.Contains(accounting.RelayHostStates, k) {
			t.Errorf("state %q outside the fixed enum", k)
		}
	}
}

func gBeat(hid, tag, class, state string, age time.Duration, beat bool) model.HostSnapshot {
	s := gHost(hid, tag)
	s.Host.State = state
	if class != "" {
		s.Labels = map[string]model.Label{"host": {Axis: "host", Value: class}}
	}
	if beat {
		at := t0.Add(-age)
		s.Host.LastHeartbeat = &at
	}
	return s
}

func heartbeatSnaps() []model.HostSnapshot {
	return []model.HostSnapshot{
		gBeat("node-1", model.TagAgentHost, "alwayson", model.HostActive, 10*time.Second, true),
		gBeat("node-2", model.TagAgentHost, "alwayson", model.HostUnverified, 299*time.Second, true),
		gBeat("node-3", model.TagAgentHost, "alwayson", model.HostDraining, 300*time.Second, true), // edge: stale
		gBeat("node-4", model.TagAgentHost, "alwayson", model.HostOffline, 2*time.Hour, true),
		gBeat("lap", model.TagMobile, "mobile", model.HostMobile, 90*time.Second, true),
		gBeat("odd", model.TagAgentHost, "bogus-class", model.HostActive, 400*time.Second, true), // class outside vocab: unknown
		gBeat("node-6", model.TagAgentHost, "", model.HostUnverified, 0, false),                  // never, counted
		gBeat("workstation-alpha", model.TagUnknown, "", model.HostUnverified, 0, false),         // no agent tag: not "never"
		gBeat("laptop-1", model.TagAgentHost, "alwayson", model.HostActive, 9*time.Hour, true),   // excluded: counted nowhere
		gBeat("home-pc", model.TagUnknown, "", model.HostUnverified, 0, false),                   // excluded
	}
}

func TestHostCountsHeartbeat(t *testing.T) {
	got := counts(t, gaugeRig(t, heartbeatSnaps(), nil))
	wantStates := map[string]int64{"unverified": 3, "active": 2, "draining": 1, "mobile": 1, "offline": 1}
	for _, s := range accounting.HostStateNames {
		if got.States[s] != wantStates[s] {
			t.Errorf("states[%s] = %d, want %d (all %v)", s, got.States[s], wantStates[s], got.States)
		}
	}
	wantStale := map[string]int64{"alwayson": 2, "mobile": 0, "unknown": 1}
	for _, c := range accounting.HostClassNames {
		if got.HeartbeatStale[c] != wantStale[c] {
			t.Errorf("stale[%s] = %d, want %d", c, got.HeartbeatStale[c], wantStale[c])
		}
	}
	if got.HeartbeatNever != 1 {
		t.Errorf("never = %d, want 1", got.HeartbeatNever)
	}
	wantMax := map[string]float64{"alwayson": 7200, "mobile": 90, "unknown": 400}
	if !reflect.DeepEqual(got.HeartbeatAgeMax, wantMax) {
		t.Errorf("age max %v, want %v", got.HeartbeatAgeMax, wantMax)
	}
	empty := counts(t, gaugeRig(t, nil, nil))
	if len(empty.HeartbeatAgeMax) != 0 || empty.HeartbeatNever != 0 {
		t.Errorf("no hosts: %+v", empty)
	}
}

func TestHeartbeatGaugesMetricsExactLines(t *testing.T) {
	body := gaugeRig(t, heartbeatSnaps(), nil).do("GET", "/metrics", addrNode2, nil).Body.String()
	fams := []string{"fleet_hosts_state", "fleet_hosts_heartbeat_stale", "fleet_hosts_heartbeat_never", "fleet_host_heartbeat_age_seconds_max"}
	want := []string{
		`fleet_hosts_state{state="unverified"} 3`,
		`fleet_hosts_state{state="active"} 2`,
		`fleet_hosts_state{state="draining"} 1`,
		`fleet_hosts_state{state="mobile"} 1`,
		`fleet_hosts_state{state="offline"} 1`,
		`fleet_hosts_heartbeat_stale{host_class="alwayson"} 2`,
		`fleet_hosts_heartbeat_stale{host_class="mobile"} 0`,
		`fleet_hosts_heartbeat_stale{host_class="unknown"} 1`,
		`fleet_hosts_heartbeat_never 1`,
		`fleet_host_heartbeat_age_seconds_max{host_class="alwayson"} 7200`,
		`fleet_host_heartbeat_age_seconds_max{host_class="mobile"} 90`,
		`fleet_host_heartbeat_age_seconds_max{host_class="unknown"} 400`,
	}
	if got := metricLines(body, fams...); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, f := range fams {
		if !strings.Contains(body, "# TYPE "+f+" gauge\n") {
			t.Errorf("%s lacks TYPE gauge", f)
		}
	}
	for _, leak := range []string{"node-1", "node-3", "lap", "odd", "laptop-1", "workstation-alpha", "bogus"} {
		if strings.Contains(strings.Join(metricLines(body, fams...), "\n"), leak) {
			t.Errorf("heartbeat gauges leak %q", leak)
		}
	}
	// No heartbeating host: the max family is absent, never 0.
	if got := metricLines(gaugeRig(t, nil, nil).do("GET", "/metrics", addrNode2, nil).Body.String(), "fleet_host_heartbeat_age_seconds_max"); len(got) != 0 {
		t.Fatalf("absent case: %v", got)
	}
}
