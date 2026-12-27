package api

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

const (
	cwT1 = "019e0000-0000-7000-8000-000000000001"
	cwT2 = "019e0000-0000-7000-8000-000000000002"
	cwT3 = "019e0000-0000-7000-8000-000000000003"
)

// cwStore adds the optional CodexWallReader and CodexWallApplier to the fake store.
type cwStore struct {
	*fakeStore
	facts   map[string]map[string]string
	at      map[string]time.Time
	applied map[string]map[string]string
}

func (c *cwStore) CodexWallFacts(_ context.Context, hid string) (map[string]string, time.Time, bool, error) {
	f, ok := c.facts[hid]
	return f, c.at[hid], ok, nil
}

func (c *cwStore) ApplyCodexWall(_ context.Context, hid string, facts map[string]string, _ time.Time) error {
	if c.applied == nil {
		c.applied = map[string]map[string]string{}
	}
	c.applied[hid] = facts
	return nil
}

// cwRow builds one codexwall.t.<n> value; kv overrides the defaults.
func cwRow(kv ...string) string {
	m := map[string]string{
		"thread": cwT1, "home": "codex-acct-01", "cwd": "~/proj", "parent": "-", "state": "stopped_at_wall",
		"wall_at": "2026-11-08T01:00:00Z", "resets_at": "2026-11-09T01:00:00Z", "last_row_at": "2026-11-08T01:00:05Z",
		"life": "complete", "pct": "100.0",
	}
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == "\x00" {
			delete(m, kv[i])
		} else {
			m[kv[i]] = kv[i+1]
		}
	}
	var b []string
	for k, v := range m {
		b = append(b, k+"="+v)
	}
	return strings.Join(b, " ")
}

func cwFacts(counts string, rows ...string) map[string]string {
	f := map[string]string{
		"codexwall.state": "observed", "codexwall.observed_at": "2026-11-08T01:28:00Z", "codexwall.window_h": "48",
		"codexwall.scanned": "12", "codexwall.unreadable": "1", "codexwall.skipped_imported": "2",
		"codexwall.agent_build": "abc123", "codexwall.counts": counts,
	}
	for i, r := range rows {
		f["codexwall.t."+strconv.Itoa(i)] = r
	}
	return f
}

func TestCodexWallRowStrictParsing(t *testing.T) {
	if _, ok := parseCodexWallThread(cwRow()); !ok {
		t.Fatal("a good row was rejected")
	}
	bad := map[string]string{
		"missing key":        cwRow("pct", "\x00"),
		"unknown state":      cwRow("state", "resting"),
		"unknown life":       cwRow("life", "sleeping"),
		"null wall_at":       cwRow("wall_at", "-"),
		"bad wall_at":        cwRow("wall_at", "yesterday"),
		"bad resets_at":      cwRow("resets_at", "2026-13-40T00:00:00Z"),
		"bad pct":            cwRow("pct", "lots"),
		"negative pct":       cwRow("pct", "-5"),
		"NaN pct":            cwRow("pct", "NaN"),
		"Inf pct":            cwRow("pct", "+Inf"),
		"null thread":        cwRow("thread", "-"),
		"unsafe char":        cwRow("cwd", "a;b"),
		"duplicate key":      cwRow() + " pct=1.0",
		"word without equal": cwRow() + " stray",
	}
	for name, raw := range bad {
		if _, ok := parseCodexWallThread(raw); ok {
			t.Errorf("%s: row accepted: %s", name, raw)
		}
	}
	v, ok := parseCodexWallThread(cwRow("resets_at", "-", "last_row_at", "-", "pct", "-", "cwd", "-"))
	if !ok || v.ResetsAt != nil || v.LastRowAt != nil || v.Pct != nil || v.Cwd != nil {
		t.Fatalf("nulls must stay null, not zero: %+v ok=%v", v, ok)
	}
	if v, ok := parseCodexWallThread(cwRow("extra", "x")); !ok || v.Thread != cwT1 {
		t.Fatal("unknown extra keys must be ignored")
	}
}

func TestCodexWallBlockStates(t *testing.T) {
	now := t0
	at := t0.Add(-time.Minute)
	good := cwFacts("stopped_at_wall=1 walled_open=0 wall_passed=0", cwRow())
	cases := []struct {
		name   string
		facts  map[string]string
		recv   time.Time
		found  bool
		state  string
		reason string
		stale  bool
	}{
		{"never reported", nil, time.Time{}, false, "absent", "no_codexwall_state", false},
		{"observed", good, at, true, "observed", "", false},
		{"observed_at older than three cadences", withFact(good, "codexwall.observed_at", "2026-11-08T01:14:00Z"), at, true, "observed", "", true},
		{"observed_at exactly 15 minutes is not stale", withFact(good, "codexwall.observed_at", "2026-11-08T01:15:00Z"), at, true, "observed", "", false},
		{"report row older than the receive limit (agent stopped)", good, t0.Add(-4 * time.Minute), true, "observed", "", true},
		{"agent error", map[string]string{"codexwall.state": "error", "codexwall.reason": "timeout", "codexwall.observed_at": "2026-11-08T01:29:00Z"}, at, true, "error", "timeout", false},
		{"agent error without reason", map[string]string{"codexwall.state": "error", "codexwall.observed_at": "2026-11-08T01:29:00Z"}, at, true, "error", "unspecified", false},
		{"agent error with a bad reason", map[string]string{"codexwall.state": "error", "codexwall.reason": "a b;c", "codexwall.observed_at": "2026-11-08T01:29:00Z"}, at, true, "error", "invalid_reason", false},
		{"unknown state", withFact(good, "codexwall.state", "healthy"), at, true, "error", "invalid_state", false},
		{"no observed_at", withFact(good, "codexwall.observed_at", "\x00"), at, true, "error", "invalid_observed_at", true},
		{"bad observed_at", withFact(good, "codexwall.observed_at", "soon"), at, true, "error", "invalid_observed_at", true},
		{"observed with no counts is not zero", withFact(good, "codexwall.counts", "\x00"), at, true, "error", "invalid_counts", false},
		{"observed with bad counts is not zero", withFact(good, "codexwall.counts", "stopped_at_wall=x walled_open=0 wall_passed=0"), at, true, "error", "invalid_counts", false},
	}
	for _, c := range cases {
		v := codexWallOf(c.facts, c.recv, c.found, now)
		if v.State != c.state || v.Reason != c.reason || v.Stale != c.stale {
			t.Errorf("%s: state=%s reason=%s stale=%v, want %s %s %v", c.name, v.State, v.Reason, v.Stale, c.state, c.reason, c.stale)
		}
	}
	v := codexWallOf(cwFacts("stopped_at_wall=0 walled_open=0 wall_passed=0"), at, true, now)
	if v.State != "observed" || v.Counts == nil || *v.Counts != (codexWallCounts{}) || len(v.Threads) != 0 || v.Scanned == nil || *v.Scanned != 12 {
		t.Fatalf("a host with zero walled threads must read observed with counts 0: %+v", v)
	}
}

func withFact(m map[string]string, k, v string) map[string]string {
	out := map[string]string{}
	for a, b := range m {
		out[a] = b
	}
	if v == "\x00" {
		delete(out, k)
	} else {
		out[k] = v
	}
	return out
}

func TestCodexWallMalformedRowsAreCountedNotDropped(t *testing.T) {
	f := cwFacts("stopped_at_wall=2 walled_open=0 wall_passed=0", cwRow(), cwRow("state", "resting"), cwRow("thread", cwT2))
	f["codexwall.truncated"] = "7"
	f["codexwall.files_capped"] = "3"
	v := codexWallOf(f, t0.Add(-time.Minute), true, t0)
	if len(v.Threads) != 2 || v.BadRows != 1 || v.Truncated != 7 || v.FilesCapped != 3 {
		t.Fatalf("threads=%d bad=%d truncated=%d capped=%d", len(v.Threads), v.BadRows, v.Truncated, v.FilesCapped)
	}
	if v.Counts.StoppedAtWall != 2 {
		t.Fatalf("counts come from the fact, not from the parsed rows: %+v", v.Counts)
	}
}

func cwFixture(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, &fakeLauncher{})
	mk := func(hid string) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: model.TagAgentHost, State: model.HostActive}}
	}
	r.store.snaps = []model.HostSnapshot{mk("node-1"), mk("node-2"), mk("node-3"), mk("node-4")}
	r.srv.Store = &cwStore{
		fakeStore: r.store,
		facts: map[string]map[string]string{
			"node-1": cwFacts("stopped_at_wall=1 walled_open=1 wall_passed=0",
				cwRow(),
				cwRow("thread", cwT2, "state", "walled_open", "life", "started", "wall_at", "2026-11-08T01:20:00Z")),
			"node-2": cwFacts("stopped_at_wall=0 walled_open=0 wall_passed=1",
				cwRow("thread", cwT3, "state", "wall_passed", "wall_at", "2026-11-08T01:25:00Z", "last_row_at", "-")),
			"node-3": cwFacts("stopped_at_wall=0 walled_open=0 wall_passed=0"),
			// node-4 reports nothing
		},
		at: map[string]time.Time{"node-1": t0.Add(-time.Minute), "node-2": t0.Add(-time.Minute), "node-3": t0.Add(-time.Minute)},
	}
	return r
}

func TestCodexWallHostAndFleetRoutes(t *testing.T) {
	r := cwFixture(t)
	for _, path := range []string{"/v1/hosts", "/v1/fleet"} {
		hosts := getDoc(t, r, path, addrMobile, 200)["hosts"].([]any)
		if len(hosts) != 4 {
			t.Fatalf("%s: %d hosts", path, len(hosts))
		}
		g := func(i int) map[string]any {
			m, ok := hosts[i].(map[string]any)["codexwall"].(map[string]any)
			if !ok {
				t.Fatalf("%s host %d: no codexwall object in %v", path, i, hosts[i])
			}
			return m
		}
		a, c, d := g(0), g(2), g(3)
		cnt := a["counts"].(map[string]any)
		if a["state"] != "observed" || a["stale"] != false || len(a["threads"].([]any)) != 2 || cnt["stopped_at_wall"] != float64(1) || cnt["walled_open"] != float64(1) {
			t.Errorf("%s node-1: %v", path, a)
		}
		if a["window_h"] != float64(48) || a["scanned"] != float64(12) || a["unreadable"] != float64(1) || a["skipped_imported"] != float64(2) || a["agent_build"] != "abc123" || a["truncated"] != float64(0) {
			t.Errorf("%s node-1 header: %v", path, a)
		}
		if c["state"] != "observed" || c["counts"].(map[string]any)["stopped_at_wall"] != float64(0) || c["threads"] != nil {
			t.Errorf("%s node-3 (no walled thread) must be observed with zero counts: %v", path, c)
		}
		if d["state"] != "absent" || d["observed_at"] != nil || d["counts"] != nil {
			t.Errorf("%s node-4 must be absent with null counts: %v", path, d)
		}
	}
}

func TestCodexWallsTakeoverList(t *testing.T) {
	r := cwFixture(t)
	doc := getDoc(t, r, "/v1/codex/walls", addrMobile, 200)
	if doc["schema"] != SchemaCodexWalls || doc["generated_at"] == nil {
		t.Fatalf("doc: %v", doc)
	}
	hosts := doc["hosts"].([]any)
	if len(hosts) != 4 {
		t.Fatalf("hosts: %v", hosts)
	}
	if h := hosts[3].(map[string]any); h["hid"] != "node-4" || h["state"] != "absent" {
		t.Errorf("a host that reports nothing is listed as absent: %v", h)
	}
	for _, x := range hosts {
		if _, ok := x.(map[string]any)["files_capped"]; !ok {
			t.Errorf("every host row carries files_capped (0 when complete): %v", x)
		}
	}
	ths := doc["threads"].([]any)
	if len(ths) != 3 {
		t.Fatalf("threads: %v", ths)
	}
	var order []string
	for _, x := range ths {
		m := x.(map[string]any)
		order = append(order, m["state"].(string)+"/"+m["hid"].(string))
	}
	if strings.Join(order, " ") != "stopped_at_wall/node-1 walled_open/node-1 wall_passed/node-2" {
		t.Errorf("order %v: stopped_at_wall first", order)
	}
	first := ths[0].(map[string]any)
	if first["thread"] != cwT1 || first["home"] != "codex-acct-01" || first["cwd"] != "~/proj" || first["parent"] != nil ||
		first["wall_at"] != "2026-11-08T01:00:00Z" || first["resets_at"] != "2026-11-09T01:00:00Z" ||
		first["last_row_age_s"] != float64(1795) || first["stale"] != false || first["resets_from"] != "thread" {
		t.Errorf("first row: %v", first)
	}
	for _, x := range ths {
		if m := x.(map[string]any); m["resets_from"] == nil {
			t.Errorf("every thread row carries resets_from: %v", m)
		}
	}
	if last := ths[2].(map[string]any); last["last_row_at"] != nil || last["last_row_age_s"] != nil {
		t.Errorf("an unknown last row time stays null, not age 0: %v", last)
	}
}

// TestCodexWallsComplete: complete is true only when a host reports and every
// heartbeating host has a fresh heartbeat and a fresh observed reading with
// nothing capped; never-heartbeating hosts are listed in not_reporting.
func TestCodexWallsComplete(t *testing.T) {
	r := cwFixture(t)
	hb := func(hid string, at *time.Time) {
		for i := range r.store.snaps {
			if r.store.snaps[i].Host.Hid == hid {
				r.store.snaps[i].Host.LastHeartbeat = at
			}
		}
	}
	fresh, old := t0.Add(-10*time.Second), t0.Add(-10*time.Minute)
	get := func() (bool, []string, []string) {
		doc := getDoc(t, r, "/v1/codex/walls", addrMobile, 200)
		var gaps, nr []string
		for _, g := range doc["incomplete"].([]any) {
			m := g.(map[string]any)
			gaps = append(gaps, m["hid"].(string)+"="+m["reason"].(string))
		}
		for _, h := range doc["not_reporting"].([]any) {
			nr = append(nr, h.(string))
		}
		return doc["complete"].(bool), gaps, nr
	}
	if c, gaps, nr := get(); c || len(gaps) != 0 || strings.Join(nr, ",") != "node-1,node-2,node-3,node-4" {
		t.Fatalf("no host ever heartbeated: complete=%v gaps=%v not_reporting=%v, want false and all four not reporting", c, gaps, nr)
	}
	hb("node-1", &fresh)
	hb("node-2", &fresh)
	hb("node-3", &fresh)
	hb("node-4", &fresh)
	if c, gaps, _ := get(); c || len(gaps) != 4 || gaps[0] != "node-1=unreadable:1" {
		t.Fatalf("an unreadable rollout may hide a wall: complete=%v gaps=%v", c, gaps)
	}
	for _, h := range []string{"node-1", "node-2", "node-3"} {
		r.srv.Store.(*cwStore).facts[h]["codexwall.unreadable"] = "0"
	}
	if c, gaps, _ := get(); c || strings.Join(gaps, ",") != "node-4=absent:no_codexwall_state" {
		t.Fatalf("a heartbeating host without a reading: complete=%v gaps=%v", c, gaps)
	}
	hb("node-4", nil)
	if c, gaps, nr := get(); !c || len(gaps) != 0 || strings.Join(nr, ",") != "node-4" {
		t.Fatalf("every heartbeating host clean: complete=%v gaps=%v not_reporting=%v", c, gaps, nr)
	}
	hb("node-3", &old)
	if c, gaps, _ := get(); c || strings.Join(gaps, ",") != "node-3=heartbeat_stale" {
		t.Fatalf("stale heartbeat: complete=%v gaps=%v", c, gaps)
	}
	hb("node-3", &fresh)
	r.srv.Store.(*cwStore).facts["node-1"]["codexwall.files_capped"] = "3"
	if c, gaps, _ := get(); c || strings.Join(gaps, ",") != "node-1=files_capped:3" {
		t.Fatalf("capped reads: complete=%v gaps=%v", c, gaps)
	}
}

// TestFillHomeResets: a walled thread whose wall row had no limit window (the
// captured shape: primary and secondary null, has_credits false)
// borrows the reset of a walled sibling on the same host and home, newest wall
// first; other hosts, other homes, earlier windows and wall_passed rows do not lend
// or borrow.
func TestFillHomeResets(t *testing.T) {
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	ptr := func(s string) *time.Time { v := at(s); return &v }
	rows := []codexWallsThread{
		{Hid: "node-2", Home: ".codex", Thread: "nores", State: CodexWallStopped, WallAt: at("2026-11-13T11:32:02Z")},
		{Hid: "node-2", Home: ".codex", Thread: "old", State: CodexWallStopped, WallAt: at("2026-11-13T11:00:00Z"), ResetsAt: ptr("2026-11-20T01:02:40Z")},
		{Hid: "node-2", Home: ".codex", Thread: "older", State: CodexWallOpen, WallAt: at("2026-11-13T10:00:00Z"), ResetsAt: ptr("2026-11-19T01:00:00Z")},
		{Hid: "node-2", Home: ".codex", Thread: "prevwindow", State: CodexWallStopped, WallAt: at("2026-11-13T11:31:00Z"), ResetsAt: ptr("2026-11-13T11:31:30Z")},
		{Hid: "node-2", Home: ".codex", Thread: "passed", State: CodexWallPassed, WallAt: at("2026-11-13T11:31:50Z"), ResetsAt: ptr("2026-11-21T00:00:00Z")},
		{Hid: "node-1", Home: ".codex", Thread: "otherhost", State: CodexWallStopped, WallAt: at("2026-11-13T11:31:55Z"), ResetsAt: ptr("2026-11-22T00:00:00Z")},
		{Hid: "node-2", Home: "codex-acct-01", Thread: "otherhome", State: CodexWallStopped, WallAt: at("2026-11-13T11:31:58Z"), ResetsAt: ptr("2026-11-23T00:00:00Z")},
		{Hid: "node-2", Home: "lonely", Thread: "alone", State: CodexWallStopped, WallAt: at("2026-11-13T11:32:00Z")},
		{Hid: "node-2", Home: ".codex", Thread: "passednores", State: CodexWallPassed, WallAt: at("2026-11-13T11:32:03Z")},
	}
	fillHomeResets(rows)
	got := map[string]codexWallsThread{}
	for _, r := range rows {
		got[r.Thread] = r
	}
	if r := got["nores"]; r.ResetsFrom != "home" || r.ResetsAt == nil || !r.ResetsAt.Equal(at("2026-11-20T01:02:40Z")) {
		t.Errorf("nores: from=%q at=%v, want home 2026-11-20T01:02:40Z (newest walled sibling on node-2 .codex)", r.ResetsFrom, r.ResetsAt)
	}
	if r := got["alone"]; r.ResetsFrom != "none" || r.ResetsAt != nil {
		t.Errorf("alone: a home with no sibling reset stays none: %q %v", r.ResetsFrom, r.ResetsAt)
	}
	if r := got["passednores"]; r.ResetsFrom != "none" || r.ResetsAt != nil {
		t.Errorf("passednores: a wall_passed row never borrows: %q %v", r.ResetsFrom, r.ResetsAt)
	}
	if r := got["old"]; r.ResetsFrom != "thread" {
		t.Errorf("own reset reads thread: %q", r.ResetsFrom)
	}
}

func TestCodexWallsNoReaderAndBadParam(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{{Host: model.Host{Hid: "node-1", RegistryName: "a1", Tag: model.TagAgentHost, State: model.HostActive}}}
	getDoc(t, r, "/v1/codex/walls", addrMobile, 501)
	hosts := getDoc(t, r, "/v1/hosts", addrMobile, 200)["hosts"].([]any)
	if _, ok := hosts[0].(map[string]any)["codexwall"]; ok {
		t.Error("codexwall present on /v1/hosts without a reader")
	}
	fl := getDoc(t, r, "/v1/fleet", addrMobile, 200)["hosts"].([]any)
	if v, ok := fl[0].(map[string]any)["codexwall"]; !ok || v != nil {
		t.Errorf("fleet codexwall = %v (present=%v), want null", v, ok)
	}
	r2 := cwFixture(t)
	getDoc(t, r2, "/v1/codex/walls?x=1", addrMobile, 400)
}

func TestCodexWallFactsReachTheStoreThroughPutHost(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	st := &cwStore{fakeStore: r.store}
	r.srv.Store = st
	facts := map[string]string{"codexwall.state": "observed", "codexwall.counts": "stopped_at_wall=0 walled_open=0 wall_passed=0"}
	rep := agent.HostReport{Schema: agent.SchemaHost, Hid: "node-2", Tag: "agent-host", Report: probe.Report{Schema: probe.Schema, Host: "node-2", Facts: facts}}
	w := r.do("PUT", "/v1/hosts/node-2", addrNode2, rep)
	if w.Code != 204 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	if st.applied["node-2"]["codexwall.state"] != "observed" {
		t.Fatalf("ApplyCodexWall not called with the report's facts: %v", st.applied)
	}
}
