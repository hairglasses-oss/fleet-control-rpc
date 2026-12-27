package api

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// uptimeStore adds fixed uptimes (the same for every window) to diskStore.
type uptimeStore struct {
	*diskStore
	ups      map[string]model.Uptime
	recorded []string
	recErr   error
}

func (u *uptimeStore) RecordUptime(_ context.Context, hid string, _ time.Time) error {
	u.recorded = append(u.recorded, hid)
	return u.recErr
}

func (u *uptimeStore) Uptimes(context.Context, time.Duration, time.Time) (map[string]model.Uptime, error) {
	return u.ups, nil
}

func withRTT(f model.HostFacts, target string, maxMs float64) model.HostFacts {
	r := *f.Resources
	r.RTTTarget, r.RTTMaxMs = target, &maxMs
	return model.HostFacts{Resources: &r}
}

func up(expected int64, ratio float64) model.Uptime {
	return model.Uptime{WindowS: 86400, ExpectedMinutes: expected, HeardMinutes: int64(float64(expected) * ratio), Ratio: ratio}
}

func uptimeRig(t *testing.T) *rig {
	t.Helper()
	r := diskRig(t)
	ds := r.srv.Store.(*diskStore)
	ds.facts["node-1"] = withRTT(ds.facts["node-1"], "workstation-alpha", 30)
	ds.facts["node-2"] = withRTT(ds.facts["node-2"], "node-1", 5)
	ds.facts["node-3"] = withRTT(ds.facts["node-3"], "node-1", 999) // stale report: not counted
	ds.facts["lap"] = withRTT(ds.facts["lap"], "node-1", 2)
	ds.facts["laptop-1"] = withRTT(ds.facts["laptop-1"], "node-1", 500) // excluded
	r.srv.Store = &uptimeStore{diskStore: ds, ups: map[string]model.Uptime{
		"node-1":   up(1440, 1),
		"node-2":   up(1440, 0.95), // below SLO
		"node-3":   up(59, 0.5),    // under 60 minutes: not counted
		"node-4":   up(60, 0.99),   // edge: exactly the SLO is not below
		"lap":      up(100, 0.98),  // mobile, below
		"laptop-1": up(1440, 0.1),  // excluded
	}}
	return r
}

func TestHostCountsRTTUptime(t *testing.T) {
	got := counts(t, uptimeRig(t))
	for name, pair := range map[string][2]any{
		"rtt reporting":    {got.RTTReporting, map[string]int64{"alwayson": 2, "mobile": 1}},
		"rtt max":          {got.RTTMaxMs, map[string]float64{"alwayson": 30, "mobile": 2}},
		"uptime reporting": {got.UptimeReporting, map[string]int64{"alwayson": 3, "mobile": 1}},
		"uptime below":     {got.UptimeBelowSLO, map[string]int64{"alwayson": 1, "mobile": 1}},
		"uptime min":       {got.UptimeRatioMin, map[string]float64{"alwayson": 0.95, "mobile": 0.98}},
	} {
		if !reflect.DeepEqual(pair[0], pair[1]) {
			t.Errorf("%s = %v, want %v", name, pair[0], pair[1])
		}
	}
}

func TestRTTUptimeMetricsExactLines(t *testing.T) {
	body := uptimeRig(t).do("GET", "/metrics", addrNode2, nil).Body.String()
	fams := []string{"fleet_hosts_rtt_reporting", "fleet_host_rtt_ms_max", "fleet_hosts_uptime_reporting", "fleet_hosts_uptime_below_slo", "fleet_host_uptime_ratio_min"}
	want := []string{
		`fleet_hosts_rtt_reporting{host_class="alwayson"} 2`,
		`fleet_hosts_rtt_reporting{host_class="mobile"} 1`,
		`fleet_hosts_rtt_reporting{host_class="unknown"} 0`,
		`fleet_host_rtt_ms_max{host_class="alwayson"} 30`,
		`fleet_host_rtt_ms_max{host_class="mobile"} 2`,
		`fleet_hosts_uptime_reporting{host_class="alwayson"} 3`,
		`fleet_hosts_uptime_reporting{host_class="mobile"} 1`,
		`fleet_hosts_uptime_reporting{host_class="unknown"} 0`,
		`fleet_hosts_uptime_below_slo{host_class="alwayson"} 1`,
		`fleet_hosts_uptime_below_slo{host_class="mobile"} 1`,
		`fleet_hosts_uptime_below_slo{host_class="unknown"} 0`,
		`fleet_host_uptime_ratio_min{host_class="alwayson"} 0.95`,
		`fleet_host_uptime_ratio_min{host_class="mobile"} 0.98`,
	}
	if got := metricLines(body, fams...); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, f := range fams {
		if !strings.Contains(body, "# TYPE "+f+" gauge\n") {
			t.Errorf("%s lacks TYPE gauge", f)
		}
	}
	// A store without uptime or facts: counts zero, max/min families absent.
	plain := metricLines(gaugeRig(t, heartbeatSnaps(), nil).do("GET", "/metrics", addrNode2, nil).Body.String(), fams...)
	if len(plain) != 9 || strings.Contains(strings.Join(plain, "\n"), "_max{") || strings.Contains(strings.Join(plain, "\n"), "_min{") {
		t.Fatalf("plain case: %v", plain)
	}
}

func TestHostsUptimeRTTView(t *testing.T) {
	_, hosts, _ := getHostsDoc(t, uptimeRig(t))
	by := map[string]map[string]json.RawMessage{}
	for _, h := range hosts {
		var hid string
		_ = json.Unmarshal(h["hid"], &hid)
		by[hid] = h
	}
	var u uptimeView
	if err := json.Unmarshal(by["node-2"]["uptime"], &u); err != nil || u.H24 == nil || u.H24.Ratio != 0.95 || u.D7 == nil {
		t.Fatalf("node-2 uptime %s (%v)", by["node-2"]["uptime"], err)
	}
	if _, ok := by["node-6"]["uptime"]; ok {
		t.Fatal("host with no recorded minute shows uptime")
	}
	var res resourcesView
	if json.Unmarshal(by["node-1"]["resources"], &res) != nil || res.RTTTarget != "workstation-alpha" || res.RTTMaxMs == nil || *res.RTTMaxMs != 30 {
		t.Fatalf("node-1 rtt %s", by["node-1"]["resources"])
	}
}

func TestHeartbeatRecordsUptime(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.renew = model.RenewResult{Hid: "node-2", At: t0}
	us := &uptimeStore{diskStore: &diskStore{gaugeStore: &gaugeStore{fakeStore: r.store}}}
	r.srv.Store = us
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0}
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(us.recorded, []string{"node-2"}) {
		t.Fatalf("recorded %v", us.recorded)
	}
	// A failed uptime write never fails the heartbeat.
	us.recErr = errors.New("disk full")
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		t.Fatalf("uptime error failed the heartbeat: %d %q", w.Code, w.Body.String())
	}
}
