package api

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

const (
	dShaA = "6789abcdef0123456789abcdef0123456789abcd"
	dShaB = "1111111111111111111111111111111111111111"
	dShaC = "2222222222222222222222222222222222222222"
)

func tp(t time.Time) *time.Time { return &t }

func getDeploy(t *testing.T, r *rig) map[string]map[string]json.RawMessage {
	t.Helper()
	w := r.do("GET", "/v1/hosts", addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("code %d %s", w.Code, w.Body.String())
	}
	var doc struct {
		Hosts []struct {
			Hid    string                     `json:"hid"`
			Deploy map[string]json.RawMessage `json:"deploy"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]json.RawMessage{}
	for _, h := range doc.Hosts {
		if h.Deploy == nil {
			t.Fatalf("host %s has no deploy object", h.Hid)
		}
		out[h.Hid] = h.Deploy
	}
	return out
}

func dstate(d map[string]json.RawMessage) string {
	var s string
	_ = json.Unmarshal(d["state"], &s)
	return s
}

func dreason(d map[string]json.RawMessage) string {
	var s string
	_ = json.Unmarshal(d["reason"], &s)
	return s
}

// TestHostsDeployStates: the rig clock reads 2026-11-08T01:30:00Z.
func TestHostsDeployStates(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	fresh := t0.Add(-5 * time.Minute) // 01:25
	obs := func(sha string, committed *time.Time, observed time.Time) *model.DeployObservation {
		return &model.DeployObservation{
			State: "observed", Sha: sha, CommittedAt: committed, Timer: "active",
			LastTrigger: tp(observed.Add(-time.Minute)), ObservedAt: observed,
		}
	}
	host := func(hid string, d *model.DeployObservation) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: model.TagAgentHost, State: model.HostUnverified, Deploy: d}}
	}
	newest := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	r.store.snaps = []model.HostSnapshot{
		host("a-newest", obs(dShaA, tp(newest), fresh)),
		host("b-behind", obs(dShaB, tp(newest.Add(-time.Hour)), fresh)),
		// A newer commit, but its reading is 30 min old: unknown, and not the reference.
		host("c-stale", obs(dShaC, tp(newest.Add(20*time.Minute)), t0.Add(-30*time.Minute))),
		host("d-absent", &model.DeployObservation{State: "absent", Timer: "absent", ObservedAt: fresh}),
		host("e-error", &model.DeployObservation{State: "error", Timer: "unknown", ObservedAt: fresh}),
		host("f-never", nil),
		host("g-nocommit-newest", obs(dShaA, nil, fresh)),
		host("h-nocommit-other", obs(dShaB, nil, fresh)),
		host("i-same-time-other-sha", obs(dShaC, tp(newest), fresh)),
	}
	got := getDeploy(t, r)
	want := map[string][2]string{
		"a-newest": {"current", ""}, "b-behind": {"behind", ""}, "c-stale": {"unknown", "stale"},
		"d-absent": {"unknown", "absent"}, "e-error": {"unknown", "error"}, "f-never": {"unknown", "never_reported"},
		"g-nocommit-newest": {"current", ""}, "h-nocommit-other": {"unknown", "no_commit_time"},
		"i-same-time-other-sha": {"current", ""},
	}
	for hid, w := range want {
		d, ok := got[hid]
		if !ok {
			t.Fatalf("no row for %s", hid)
		}
		if dstate(d) != w[0] || dreason(d) != w[1] {
			t.Errorf("%s: state %q reason %q, want %q %q (%v)", hid, dstate(d), dreason(d), w[0], w[1], d)
		}
	}
	if s := string(got["a-newest"]["sha"]); s != `"`+dShaA+`"` {
		t.Errorf("sha %s", s)
	}
	// Exact shape of one fresh row and of a host that never reported.
	check := func(hid, wantJSON string) {
		t.Helper()
		var gotJSON map[string]any
		b, _ := json.Marshal(got[hid])
		_ = json.Unmarshal(b, &gotJSON)
		var wantV map[string]any
		_ = json.Unmarshal([]byte(wantJSON), &wantV)
		if !reflect.DeepEqual(gotJSON, wantV) {
			t.Errorf("%s = %s, want %s", hid, b, wantJSON)
		}
	}
	check("a-newest", `{"state":"current","sha":"`+dShaA+`","committed_at":"2026-11-08T01:00:00Z","timer":"active","last_trigger":"2026-11-08T01:24:00Z","observed_at":"2026-11-08T01:25:00Z"}`)
	check("f-never", `{"state":"unknown","reason":"never_reported"}`)
	check("d-absent", `{"state":"unknown","reason":"absent","timer":"absent","observed_at":"2026-11-08T01:25:00Z"}`)
}

// The 15 minute edge: a reading exactly 15 min old still counts, one second
// more does not, and a lone fresh host is its own reference (current).
func TestHostsDeployFreshEdge(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	c := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	mk := func(hid string, age time.Duration) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{
			Hid: hid, RegistryName: hid, Tag: model.TagAgentHost, State: model.HostUnverified,
			Deploy: &model.DeployObservation{State: "observed", Sha: dShaA, CommittedAt: tp(c), Timer: "active", ObservedAt: t0.Add(-age)},
		}}
	}
	r.store.snaps = []model.HostSnapshot{mk("edge", 15*time.Minute), mk("past", 15*time.Minute+time.Second)}
	got := getDeploy(t, r)
	if dstate(got["edge"]) != "current" || dstate(got["past"]) != "unknown" || dreason(got["past"]) != "stale" {
		t.Fatalf("edge %v past %v", got["edge"], got["past"])
	}
}

// A fleet where every reading is stale or missing has no reference and no
// host is ever "current" (ops: no deploy => UNKNOWN, never current).
func TestHostsDeployNoFreshReferenceNeverCurrent(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	old := t0.Add(-time.Hour)
	r.store.snaps = []model.HostSnapshot{
		{Host: model.Host{
			Hid: "x", RegistryName: "x", Tag: model.TagAgentHost, State: model.HostUnverified,
			Deploy: &model.DeployObservation{State: "observed", Sha: dShaA, CommittedAt: tp(old), ObservedAt: old},
		}},
		{Host: model.Host{Hid: "y", RegistryName: "y", Tag: model.TagAgentHost, State: model.HostUnverified}},
	}
	for hid, d := range getDeploy(t, r) {
		if dstate(d) != "unknown" {
			t.Errorf("%s = %v", hid, d)
		}
	}
}

// TestHostViewDeployTagHasNoOmitempty: the deploy object must always be
// present, so a refactor adding omitempty cannot hide a host without a reading.
func TestHostViewDeployTagHasNoOmitempty(t *testing.T) {
	f, ok := reflect.TypeOf(hostView{}).FieldByName("Deploy")
	if !ok || f.Tag.Get("json") != "deploy" {
		t.Fatalf("hostView.Deploy tag %q", f.Tag.Get("json"))
	}
}

// TestDeployFactRoundTrip: the whole path with no fakes between the layers.
// A fixture-backed probe.Collect (the agent's collector) -> the HostReport JSON
// the agent PUTs -> the real sqlite store -> GET /v1/hosts.
func TestDeployFactRoundTrip(t *testing.T) {
	ctx := context.Background()
	r, st := realStoreRig(t, &fakeLauncher{})
	mustFile := func(root, rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const dir = "/home/dev/deploy/scripts"
	timer := "LoadState=loaded\nActiveState=active\nLastTriggerUSec=Sun 2026-11-08 01:20:00 UTC\n"
	collect := func(root string, at time.Time) agent.HostReport {
		rep := probe.Collect(ctx, probe.FixtureSource{Dir: root}, probe.Options{
			DeployScriptsDir: dir, Hostname: "fx", Now: func() time.Time { return at },
		})
		// The wire: the agent encodes, the controller decodes.
		b, err := json.Marshal(agent.HostReport{Schema: agent.SchemaHost, Hid: "", Tag: model.TagAgentHost, Report: rep})
		if err != nil {
			t.Fatal(err)
		}
		var hr agent.HostReport
		if err := json.Unmarshal(b, &hr); err != nil {
			t.Fatal(err)
		}
		return hr
	}
	// node-2: checkout at the newest commit. node-3: checkout one commit behind. node-4: no checkout.
	roots := map[string]string{}
	for hid, sha := range map[string]string{"node-2": dShaA, "node-3": dShaB} {
		root := t.TempDir()
		mustFile(root, dir+"/.git/HEAD", "ref: refs/heads/deploy\n")
		mustFile(root, dir+"/.git/refs/heads/deploy", sha+"\n")
		mustFile(root, "cmd/systemctl.__user.out", timer)
		roots[hid] = root
	}
	mustFile(roots["node-2"], "cmd/git._C.out", "1794339573\n") // 2026-11-10 19:39:33Z
	mustFile(roots["node-3"], "cmd/git._C.out", "1794336000\n")
	roots["node-4"] = t.TempDir()
	mustFile(roots["node-4"], "cmd/systemctl.__user.out", "LoadState=not-found\nActiveState=inactive\nLastTriggerUSec=\n")

	// Run the controller clock at the report time so nothing is stale.
	at := time.Date(2026, 11, 10, 20, 0, 0, 0, time.UTC)
	r.srv.Now = func() time.Time { return at }
	for _, hid := range []string{"node-3", "node-4"} {
		if err := st.EnsureHost(ctx, model.RegistryHost{Hid: hid, RegistryName: hid, SSHAlias: hid, Platform: "linux"}, at); err != nil {
			t.Fatal(err)
		}
	}
	for hid, root := range roots {
		hr := collect(root, at.Add(-time.Minute))
		hr.Hid = hid
		if err := st.ApplyHostReport(ctx, hr, at); err != nil {
			t.Fatalf("%s: %v", hid, err)
		}
	}
	got := getDeploy(t, r)
	if dstate(got["node-2"]) != "current" || dstate(got["node-3"]) != "behind" {
		t.Fatalf("node-2 %v node-3 %v", got["node-2"], got["node-3"])
	}
	if dstate(got["node-4"]) != "unknown" || dreason(got["node-4"]) != "absent" {
		t.Fatalf("node-4 %v", got["node-4"])
	}
	if string(got["node-2"]["sha"]) != `"`+dShaA+`"` || string(got["node-2"]["committed_at"]) != `"2026-11-10T19:39:33Z"` ||
		string(got["node-2"]["timer"]) != `"active"` || string(got["node-2"]["last_trigger"]) != `"2026-11-08T01:20:00Z"` ||
		string(got["node-2"]["observed_at"]) != `"2026-11-10T19:59:00Z"` {
		t.Fatalf("node-2 fields %v", got["node-2"])
	}
	// The same host a day later with no new report: stale, so unknown.
	r.srv.Now = func() time.Time { return at.Add(16 * time.Minute) }
	if g := getDeploy(t, r); dstate(g["node-2"]) != "unknown" || dreason(g["node-2"]) != "stale" {
		t.Fatalf("after 16 min: %v", g["node-2"])
	}
}
