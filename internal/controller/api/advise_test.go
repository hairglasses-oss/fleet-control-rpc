package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func apf(v float64) *float64 { return &v }

func adviseHost(hid string, load float64, nproc int, psi60 *float64, hbAge time.Duration) model.HostSnapshot {
	hb := t0.Add(-hbAge)
	return model.HostSnapshot{
		Host:  model.Host{Hid: hid, RegistryName: "r-" + hid, Tag: model.TagAgentHost, State: model.HostUnverified, LastHeartbeat: &hb},
		Load1: load, NProc: nproc, Pressure: model.Pressure{CPUSomeAvg60: psi60, CPUSomeAvg10: psi60},
	}
}

type adviseOut struct {
	Schema string  `json:"schema"`
	Pick   *string `json:"pick"`
	Note   string  `json:"note"`
	Limits struct {
		MaxLoadPerCPU   float64 `json:"max_load_per_cpu"`
		MaxCPUSomeAvg60 float64 `json:"max_cpu_some_avg60"`
		MaxSessions     *int    `json:"max_sessions"`
		RequireVerified bool    `json:"require_verified"`
	} `json:"limits"`
	Rows []struct {
		Hid      string   `json:"hid"`
		Verdict  string   `json:"verdict"`
		Reasons  []string `json:"reasons"`
		Verified bool     `json:"verified"`
		Load     *struct {
			PerCPU       *float64 `json:"per_cpu"`
			CPUSomeAvg60 *float64 `json:"cpu_some_avg60"`
			MemSomeAvg10 *float64 `json:"mem_some_avg10"`
			AgeS         int64    `json:"age_s"`
			Fresh        bool     `json:"fresh"`
			LiveSessions *int     `json:"live_sessions"`
		} `json:"load"`
	} `json:"rows"`
}

func getAdvise(t *testing.T, r *rig, query string) adviseOut {
	t.Helper()
	w := r.do("GET", "/v1/advise"+query, addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("code %d body %s", w.Code, w.Body.String())
	}
	var out adviseOut
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	return out
}

func adviseRowOf(t *testing.T, out adviseOut, hid string) (verdict string, reasons string) {
	t.Helper()
	for _, row := range out.Rows {
		if row.Hid == hid {
			return row.Verdict, strings.Join(row.Reasons, "; ")
		}
	}
	t.Fatalf("no row for %s", hid)
	return "", ""
}

// The fleet as Observed 6:10 AM PST: node-1 saturated, node-6 quiet.
func adviseFleet() []model.HostSnapshot {
	mobile := adviseHost("lap", 0.2, 8, apf(0.1), 5*time.Second)
	mobile.Host.Tag = model.TagMobile
	draining := adviseHost("node-9", 0.2, 8, apf(0.1), 5*time.Second)
	draining.Host.State = model.HostDraining
	never := adviseHost("node-8", 0.2, 8, apf(0.1), 5*time.Second)
	never.Host.LastHeartbeat = nil
	return []model.HostSnapshot{
		adviseHost("node-1", 190, 32, apf(68.4), 5*time.Second), // load and psi over
		adviseHost("node-2", 21, 32, apf(30.5), 5*time.Second),  // psi over
		adviseHost("node-3", 4, 8, apf(2), 200*time.Second),     // heartbeat stale
		adviseHost("node-4", 12, 12, nil, 5*time.Second),        // psi not reported
		adviseHost("node-5", 3, 0, apf(2), 5*time.Second),       // nproc unknown
		adviseHost("node-6", 12.7, 12, apf(21), 5*time.Second),  // eligible
		adviseHost("node-7", 6, 12, apf(21), 5*time.Second),     // eligible, quieter
		mobile, draining, never,
	}
}

func TestAdviseVerdictsAndPick(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = adviseFleet()
	out := getAdvise(t, r, "")
	if out.Schema != SchemaAdvise || out.Limits.MaxLoadPerCPU != 2.0 || out.Limits.MaxCPUSomeAvg60 != 25.0 || out.Limits.MaxSessions != nil {
		t.Fatalf("schema/limits %+v", out)
	}
	if !strings.Contains(out.Note, "advice only") {
		t.Fatalf("note %q", out.Note)
	}
	if out.Pick == nil || *out.Pick != "node-7" {
		t.Fatalf("pick %v, want node-7 (lowest load per cpu among eligible)", out.Pick)
	}
	if len(out.Rows) != 10 || out.Rows[0].Hid != "node-7" || out.Rows[1].Hid != "node-6" {
		t.Fatalf("rows %d, order %s %s", len(out.Rows), out.Rows[0].Hid, out.Rows[1].Hid)
	}
	want := map[string][2]string{
		"node-1": {"ineligible", "load per cpu 5.94 >= 2.00; cpu some avg60 68.4 >= 25.0"},
		"node-2": {"ineligible", "cpu some avg60 30.5 >= 25.0"},
		"node-3": {"unknown", "heartbeat stale 3m20s"},
		"node-4": {"unknown", "cpu pressure not reported"},
		"node-5": {"unknown", "nproc unknown"},
		"node-6": {"eligible", ""},
		"node-7": {"eligible", ""},
		"lap":    {"ineligible", "tag mobile"},
		"node-9": {"ineligible", "state draining"},
		"node-8": {"unknown", "no heartbeat"},
	}
	for hid, w := range want {
		v, why := adviseRowOf(t, out, hid)
		if v != w[0] || why != w[1] {
			t.Errorf("%s: %s %q, want %s %q", hid, v, why, w[0], w[1])
		}
	}
	// Rows are grouped eligible, unknown, ineligible: an unknown host never outranks an eligible one.
	seen := 0
	for _, row := range out.Rows {
		rank := map[string]int{"eligible": 0, "unknown": 1, "ineligible": 2}[row.Verdict]
		if rank < seen {
			t.Fatalf("row %s (%s) after a lower group", row.Hid, row.Verdict)
		}
		seen = rank
	}
}

func TestAdviseNoEligibleHostHasNullPick(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{
		adviseHost("node-1", 190, 32, apf(68.4), 5*time.Second),
		adviseHost("node-4", 12, 12, nil, 5*time.Second),
	}
	if out := getAdvise(t, r, ""); out.Pick != nil {
		t.Fatalf("pick %q, want null: an unknown host is never picked", *out.Pick)
	}
	r.store.snaps = nil
	if out := getAdvise(t, r, ""); out.Pick != nil || len(out.Rows) != 0 {
		t.Fatalf("empty fleet: %+v", out)
	}
}

func TestAdviseLimitsAndSessions(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = adviseFleet()
	r.store.sessions = map[string][]model.Session{"node-7": make([]model.Session, 40), "node-6": make([]model.Session, 3)}
	r.store.stale = map[string]bool{"node-2": true}
	// A caller-tightened load limit moves node-6 (1.06 per cpu) out.
	out := getAdvise(t, r, "?max_load_per_cpu=1.0")
	if v, why := adviseRowOf(t, out, "node-6"); v != "ineligible" || why != "load per cpu 1.06 >= 1.00" {
		t.Fatalf("node-6 %s %q", v, why)
	}
	if out.Pick == nil || *out.Pick != "node-7" {
		t.Fatalf("pick %v", out.Pick)
	}
	// A session cap moves the 40-session host out and the pick to node-6.
	out = getAdvise(t, r, "?max_sessions=30")
	if v, why := adviseRowOf(t, out, "node-7"); v != "ineligible" || why != "live sessions 40 >= 30" {
		t.Fatalf("node-7 %s %q", v, why)
	}
	if out.Pick == nil || *out.Pick != "node-6" || out.Limits.MaxSessions == nil || *out.Limits.MaxSessions != 30 {
		t.Fatalf("pick %v limits %+v", out.Pick, out.Limits)
	}
	for _, row := range out.Rows {
		if row.Hid == "node-6" && (row.Load.LiveSessions == nil || *row.Load.LiveSessions != 3) {
			t.Fatalf("node-6 live_sessions %v", row.Load.LiveSessions)
		}
		if row.Hid == "node-2" && row.Load.LiveSessions != nil {
			t.Fatalf("node-2 session list is stale: live_sessions must be null, got %d", *row.Load.LiveSessions)
		}
	}
	// verified=1 leaves no unverified host eligible.
	out = getAdvise(t, r, "?verified=1")
	if out.Pick != nil || !out.Limits.RequireVerified {
		t.Fatalf("verified=1: pick %v", out.Pick)
	}
	if v, why := adviseRowOf(t, out, "node-6"); v != "ineligible" || why != "unverified" {
		t.Fatalf("node-6 %s %q", v, why)
	}
}

func TestAdviseBadParameters(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = adviseFleet()
	for _, q := range []string{
		"?max_load_per_cpu=0", "?max_load_per_cpu=-1", "?max_load_per_cpu=x", "?max_load_per_cpu=NaN",
		"?max_cpu_some_avg60=0", "?max_cpu_some_avg60=101", "?max_sessions=0", "?max_sessions=1.5", "?verified=yes", "?hosts=node-1",
	} {
		if w := r.do("GET", "/v1/advise"+q, addrMobile, nil); w.Code != 400 {
			t.Errorf("%s: code %d, want 400 (a bad limit is never silently ignored)", q, w.Code)
		}
	}
}

// TestAdviseIsReadOnly: asking changes no lease, placement or host state.
func TestAdviseIsReadOnly(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = adviseFleet()
	before, _ := json.Marshal(r.store.snaps)
	getAdvise(t, r, "")
	after, _ := json.Marshal(r.store.snaps)
	if string(before) != string(after) {
		t.Fatal("snapshots changed")
	}
	if n := len(r.store.placements); n != 0 {
		t.Fatalf("%d placements recorded by an advise call", n)
	}
}

// TestHostsLoadView: /v1/hosts carries the same reading; a host that never
// sent a heartbeat has no load object at all.
func TestHostsLoadView(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	never := adviseHost("node-8", 0.2, 8, apf(0.1), 5*time.Second)
	never.Host.LastHeartbeat = nil
	r.store.snaps = []model.HostSnapshot{adviseHost("node-1", 190, 32, apf(68.4), 5*time.Second), adviseHost("node-3", 4, 0, nil, 200*time.Second), never}
	_, hosts, _ := getHostsDoc(t, r)
	byHid := map[string]map[string]json.RawMessage{}
	for _, h := range hosts {
		var hid string
		_ = json.Unmarshal(h["hid"], &hid)
		byHid[hid] = h
	}
	var l struct {
		Load1        float64  `json:"load1"`
		NProc        int      `json:"nproc"`
		PerCPU       *float64 `json:"per_cpu"`
		CPUSomeAvg60 *float64 `json:"cpu_some_avg60"`
		MemSomeAvg10 *float64 `json:"mem_some_avg10"`
		AgeS         int64    `json:"age_s"`
		Fresh        bool     `json:"fresh"`
	}
	if err := json.Unmarshal(byHid["node-1"]["load"], &l); err != nil {
		t.Fatalf("node-1 load: %v (%s)", err, byHid["node-1"]["load"])
	}
	if l.Load1 != 190 || l.NProc != 32 || l.PerCPU == nil || *l.PerCPU != 190.0/32 || l.CPUSomeAvg60 == nil || *l.CPUSomeAvg60 != 68.4 || l.MemSomeAvg10 != nil || l.AgeS != 5 || !l.Fresh {
		t.Fatalf("node-1 load %+v", l)
	}
	if !strings.Contains(string(byHid["node-1"]["load"]), `"mem_some_avg10":null`) {
		t.Fatalf("an unread value must render null: %s", byHid["node-1"]["load"])
	}
	l.PerCPU, l.CPUSomeAvg60 = nil, nil
	if err := json.Unmarshal(byHid["node-3"]["load"], &l); err != nil {
		t.Fatal(err)
	}
	if l.PerCPU != nil || l.Fresh || l.AgeS != 200 {
		t.Fatalf("node-3 load %+v: nproc 0 gives per_cpu null, a 200 s old heartbeat is not fresh", l)
	}
	if _, has := byHid["node-8"]["load"]; has {
		t.Fatalf("node-8 never sent a heartbeat: load must be absent, got %s", byHid["node-8"]["load"])
	}
}
