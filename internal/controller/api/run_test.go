package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func runReq(mut func(m map[string]any)) map[string]any {
	m := map[string]any{
		"schema": model.SchemaRun, "kind": "agent", "cmd": []string{"claude", "--resume"},
		"cwd": "/data/work", "holder": "node-1/api-worker", "env": map[string]string{"FOO": "plain-value"},
		"classes": map[string]string{"mem": "l"},
	}
	if mut != nil {
		mut(m)
	}
	return m
}

func chosen(hid string) model.Decision {
	return model.Decision{Chosen: hid, Reason: "least loaded", Candidates: []model.Candidate{{Hid: hid, Eligible: true, SeatsFree: 2}}}
}

func rigWithHost(t *testing.T, l model.Launcher, dec model.Decision) *rig {
	r := newRig(t, l)
	r.store.snaps = []model.HostSnapshot{{Host: model.Host{Hid: "node-2", RegistryName: "studio-host-2", Tag: "agent-host", State: "active"}}}
	r.placer.dec = dec
	return r
}

func onlyID(t *testing.T, r *rig) string {
	t.Helper()
	if len(r.store.order) != 1 {
		t.Fatalf("placements created: %v", r.store.order)
	}
	return r.store.order[0]
}

func TestRunNoEligibleHost(t *testing.T) {
	dec := model.Decision{Reason: "no eligible host", Candidates: []model.Candidate{{Hid: "node-2", Reasons: []string{"mem too small"}}}}
	l := &fakeLauncher{}
	r := rigWithHost(t, l, dec)
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != 409 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	id := onlyID(t, r)
	body := decode(t, w)
	if body["schema"] != model.SchemaPlacement || body["placement_id"] != id || body["state"] != "FAILED" || body["reason"] != "no eligible host" {
		t.Errorf("body %v", body)
	}
	cands := body["decision"].(map[string]any)["candidates"].([]any)
	if len(cands) != 1 || cands[0].(map[string]any)["hid"] != "node-2" {
		t.Errorf("decision not echoed: %v", body["decision"])
	}
	stored := r.store.placements[id]
	if stored.State != model.PlFailed || !reflect.DeepEqual(stored.Decision.Candidates, dec.Candidates) || stored.Decision.Reason != dec.Reason {
		t.Errorf("stored %+v", stored)
	}
	if !reflect.DeepEqual(r.store.releases, []releaseCall{{id, "failed"}}) {
		t.Errorf("releases %v", r.store.releases)
	}
	if len(r.store.acquires) != 0 || len(l.specs) != 0 {
		t.Error("acquire or launch ran with no chosen host")
	}
	if len(r.evidence) != 1 || r.evidence[0].PlacementID != id || r.evidence[0].State != model.PlFailed {
		t.Errorf("evidence %+v", r.evidence)
	}
}

func TestRunAcquireNoSeat(t *testing.T) {
	l := &fakeLauncher{}
	r := rigWithHost(t, l, chosen("node-2"))
	r.store.acquireErr = model.ErrNoSeat
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	id := onlyID(t, r)
	body := decode(t, w)
	if w.Code != 409 || body["state"] != "FAILED" || body["reason"] != "no free seat at acquire" {
		t.Errorf("%d %v", w.Code, body)
	}
	if !reflect.DeepEqual(r.store.releases, []releaseCall{{id, "failed"}}) {
		t.Errorf("releases %v", r.store.releases)
	}
	if len(l.specs) != 0 {
		t.Error("launched without a seat")
	}
	if len(r.evidence) != 1 {
		t.Errorf("evidence calls %d", len(r.evidence))
	}
	// Any other acquire error is a 500 that still frees the placement.
	r2 := rigWithHost(t, l, chosen("node-2"))
	r2.store.acquireErr = errors.New("db locked")
	w = r2.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != 500 || r2.store.placements[r2.store.order[0]].State != model.PlFailed || strings.Contains(w.Body.String(), "db locked") {
		t.Errorf("acquire error: %d %q", w.Code, w.Body.String())
	}
}

func TestRunStarted(t *testing.T) {
	started := time.Date(2026, 11, 8, 1, 30, 2, 0, time.UTC)
	l := &fakeLauncher{res: agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: "x.scope", State: "started", StartedAt: started, Pids: []int{42}}}
	r := rigWithHost(t, l, chosen("node-2"))
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["tasks_max"] = 100 }))
	if w.Code != 201 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	id := onlyID(t, r)
	if len(id) != 26 {
		t.Errorf("id %q", id)
	}
	body := decode(t, w)
	if body["state"] != "RUNNING" || body["hid"] != "node-2" || body["unit"] != "agent-"+id+".scope" || body["slot_index"] != float64(2) ||
		body["attach_hint"] != "tmux -L agent-"+id+" attach" || body["started_at"] != "2026-11-08T01:30:02Z" {
		t.Errorf("body %v", body)
	}
	if body["launch"].(map[string]any)["state"] != "started" {
		t.Errorf("launch %v", body["launch"])
	}
	// The exact sequence of store writes.
	wantCalls := []string{"create:" + id, "node-2|" + id + "|studio-host/api-worker|agent-" + id + ".scope", "state:LAUNCHING", "state:RUNNING"}
	if got := r.store.calls(); !reflect.DeepEqual(got, wantCalls) {
		t.Errorf("calls %v, want %v", got, wantCalls)
	}
	if len(r.store.releases) != 0 {
		t.Errorf("releases %v", r.store.releases)
	}
	if len(l.specs) != 1 || l.hosts[0] != "node-2" {
		t.Fatalf("launches %v on %v", l.specs, l.hosts)
	}
	want := agent.LaunchSpec{
		Schema: agent.SchemaLaunch, Kind: "agent", PlacementID: id, Cmd: []string{"claude", "--resume"}, Cwd: "/data/work",
		Env:            map[string]string{"FOO": "plain-value"},
		MemoryMaxBytes: agent.DefaultMemoryMax, MemoryHighBytes: agent.DefaultMemoryHigh, TasksMax: 100,
	}
	if !reflect.DeepEqual(l.specs[0], want) {
		t.Errorf("spec %+v\nwant %+v", l.specs[0], want)
	}
	if len(r.evidence) != 1 || r.evidence[0].State != model.PlRunning || r.evidence[0].Launch == nil {
		t.Errorf("evidence %+v", r.evidence)
	}
	// GET by id returns the same document.
	g := r.do("GET", "/v1/placements/"+id, addrNode2, nil)
	if g.Code != 200 {
		t.Fatalf("get %d", g.Code)
	}
	gb := decode(t, g)
	if gb["state"] != "RUNNING" || gb["attach_hint"] != body["attach_hint"] || gb["placement_id"] != id {
		t.Errorf("get body %v", gb)
	}
	if r.do("GET", "/v1/placements/nope", addrNode2, nil).Code != 404 {
		t.Error("missing placement is not 404")
	}
}

func TestRunMemoryOverridesKept(t *testing.T) {
	l := &fakeLauncher{res: agent.LaunchResult{State: "started"}}
	r := rigWithHost(t, l, chosen("node-2"))
	r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["memory_max_bytes"] = 8 << 30
		m["memory_high_bytes"] = 6 << 30
	}))
	if s := l.specs[0]; s.MemoryMaxBytes != 8<<30 || s.MemoryHighBytes != 6<<30 || s.TasksMax != agent.DefaultTasksMax {
		t.Errorf("spec %+v", s)
	}
}

func TestRunLauncherErrorIsStartUnknownAndNoRelaunch(t *testing.T) {
	l := &fakeLauncher{err: errors.New("ssh: connection reset"), res: agent.LaunchResult{State: "started"}}
	r := rigWithHost(t, l, chosen("node-2"))
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	id := onlyID(t, r)
	if w.Code != 202 || decode(t, w)["state"] != "START_UNKNOWN" {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	if len(l.specs) != 1 {
		t.Errorf("Launch called %d times, want exactly 1", len(l.specs))
	}
	last := r.store.states[len(r.store.states)-1]
	if last.State != model.PlStartUnknown || last.Launch != nil {
		t.Errorf("last state write %+v", last)
	}
	if len(r.store.releases) != 0 {
		t.Errorf("a START_UNKNOWN placement must keep its seat: %v", r.store.releases)
	}
	if r.store.placements[id].State != model.PlStartUnknown || len(r.evidence) != 1 {
		t.Errorf("stored %v evidence %d", r.store.placements[id].State, len(r.evidence))
	}
	if strings.Contains(w.Body.String(), "connection reset") {
		t.Error("transport error text leaked")
	}
}

func TestRunLaunchResultMapping(t *testing.T) {
	tests := []struct {
		name         string
		res          agent.LaunchResult
		code         int
		state        string
		wantReleases int
		wantReason   string
	}{
		{"unknown", agent.LaunchResult{State: "unknown", Reason: "systemctl show: bus"}, 202, "START_UNKNOWN", 0, "systemctl show: bus"},
		{"unrecognised state is not failure", agent.LaunchResult{State: "weird"}, 202, "START_UNKNOWN", 0, ""},
		{"refused", agent.LaunchResult{State: "refused", Reason: "cmd is empty"}, 422, "FAILED", 1, "cmd is empty"},
		{"failed", agent.LaunchResult{State: "failed", Reason: "systemd-run: exit 1"}, 422, "FAILED", 1, "systemd-run: exit 1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := &fakeLauncher{res: tc.res}
			r := rigWithHost(t, l, chosen("node-2"))
			w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
			id := onlyID(t, r)
			body := decode(t, w)
			if w.Code != tc.code || body["state"] != tc.state || body["reason"] != tc.wantReason && tc.wantReason != "" {
				t.Fatalf("%d %v", w.Code, body)
			}
			if len(r.store.releases) != tc.wantReleases {
				t.Fatalf("releases %v", r.store.releases)
			}
			if tc.wantReleases == 1 {
				if r.store.releases[0] != (releaseCall{id, "failed"}) {
					t.Errorf("release %v", r.store.releases[0])
				}
				// The launch result is attached with a LAUNCHING write; the
				// release then moves the placement to FAILED. Exact sequence.
				wantCalls := []string{
					"create:" + id, "node-2|" + id + "|studio-host/api-worker|agent-" + id + ".scope",
					"state:LAUNCHING", "state:LAUNCHING", "release:failed",
				}
				if got := r.store.calls(); !reflect.DeepEqual(got, wantCalls) {
					t.Errorf("calls %v, want %v", got, wantCalls)
				}
				last := r.store.states[len(r.store.states)-1]
				if last.State != model.PlLaunching || last.Launch == nil || last.Launch.State != tc.res.State {
					t.Errorf("last state write %+v", last)
				}
				if r.store.states[0].Launch != nil {
					t.Errorf("first LAUNCHING write carries a launch result: %+v", r.store.states[0])
				}
				if r.store.placements[id].State != model.PlFailed {
					t.Errorf("stored state %s", r.store.placements[id].State)
				}
			}
			if len(l.specs) != 1 || len(r.evidence) != 1 {
				t.Errorf("launches %d evidence %d", len(l.specs), len(r.evidence))
			}
		})
	}
}

func TestRunDryRun(t *testing.T) {
	argv := []string{"systemd-run", "--user", "--scope", "--unit=agent-x.scope", "--", "tmux"}
	dry := &dryLauncher{
		fakeLauncher: fakeLauncher{res: agent.LaunchResult{State: "started"}},
		// What the real agent returns for --dry-run: state failed, the no-exec
		// error as reason and the argv it would have run.
		dryRes: agent.LaunchResult{
			Schema: agent.SchemaLaunch, Unit: "agent-x.scope", State: "failed",
			Reason: "set-property: " + agent.ErrNoExec.Error(), Argv: argv, SliceArgv: []string{"systemctl", "--user", "set-property"},
		},
	}
	r := rigWithHost(t, dry, chosen("node-2"))
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
	id := onlyID(t, r)
	body := decode(t, w)
	if w.Code != 200 || body["state"] != "CANCELLED" {
		t.Fatalf("%d %v", w.Code, body)
	}
	got := body["launch"].(map[string]any)["argv"].([]any)
	if len(got) != len(argv) || got[0] != "systemd-run" || got[len(got)-1] != "tmux" {
		t.Errorf("argv %v", got)
	}
	if _, has := body["attach_hint"]; has {
		t.Error("a cancelled dry run has no attach hint")
	}
	if len(dry.specs) != 0 || len(dry.drySpecs) != 1 {
		t.Errorf("Launch %d, LaunchDryRun %d", len(dry.specs), len(dry.drySpecs))
	}
	if !reflect.DeepEqual(r.store.releases, []releaseCall{{id, "cancelled"}}) {
		t.Errorf("releases %v", r.store.releases)
	}
	// Exact order: the launch result is attached with a LAUNCHING write, then
	// the lease is released as cancelled.
	wantCalls := []string{
		"create:" + id, "node-2|" + id + "|studio-host/api-worker|agent-" + id + ".scope",
		"state:LAUNCHING", "state:LAUNCHING", "release:cancelled",
	}
	if got := r.store.calls(); !reflect.DeepEqual(got, wantCalls) {
		t.Errorf("calls %v, want %v", got, wantCalls)
	}
	if last := r.store.states[1]; last.Launch == nil || len(last.Launch.Argv) != len(argv) {
		t.Errorf("dry-run result not attached: %+v", last)
	}
	if r.store.placements[id].State != model.PlCancelled || len(r.evidence) != 1 || r.evidence[0].State != model.PlCancelled {
		t.Errorf("stored %v evidence %v", r.store.placements[id].State, r.evidence)
	}

	t.Run("literal dry-run state", func(t *testing.T) {
		d := &dryLauncher{dryRes: agent.LaunchResult{State: "dry-run", Argv: argv}}
		rr := rigWithHost(t, d, chosen("node-2"))
		w := rr.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		if w.Code != 200 || decode(t, w)["state"] != "CANCELLED" {
			t.Errorf("%d %q", w.Code, w.Body.String())
		}
	})
	t.Run("refused spec", func(t *testing.T) {
		d := &dryLauncher{dryRes: agent.LaunchResult{State: "refused", Reason: "cmd is empty"}}
		rr := rigWithHost(t, d, chosen("node-2"))
		w := rr.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		if w.Code != 422 || decode(t, w)["state"] != "FAILED" || len(rr.store.releases) != 1 || rr.store.releases[0].Reason != "failed" {
			t.Errorf("%d %q %v", w.Code, w.Body.String(), rr.store.releases)
		}
		id := onlyID(t, rr)
		wantCalls := []string{
			"create:" + id, "node-2|" + id + "|studio-host/api-worker|agent-" + id + ".scope",
			"state:LAUNCHING", "state:LAUNCHING", "release:failed",
		}
		if got := rr.store.calls(); !reflect.DeepEqual(got, wantCalls) {
			t.Errorf("calls %v, want %v", got, wantCalls)
		}
	})
	t.Run("failed with empty argv is not a dry run", func(t *testing.T) {
		// set-property or validation failed before any argv was built.
		d := &dryLauncher{dryRes: agent.LaunchResult{State: "failed", Reason: "set-property: boom"}}
		rr := rigWithHost(t, d, chosen("node-2"))
		w := rr.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		body := decode(t, w)
		if w.Code != 422 || body["state"] != "FAILED" || body["reason"] != "set-property: boom" {
			t.Fatalf("%d %q", w.Code, w.Body.String())
		}
		id := onlyID(t, rr)
		if !reflect.DeepEqual(rr.store.releases, []releaseCall{{id, "failed"}}) {
			t.Errorf("releases %v", rr.store.releases)
		}
		if rr.store.placements[id].State != model.PlFailed || len(rr.evidence) != 1 || rr.evidence[0].State != model.PlFailed {
			t.Errorf("stored %v evidence %v", rr.store.placements[id].State, rr.evidence)
		}
		if len(d.specs) != 0 || len(d.drySpecs) != 1 {
			t.Errorf("Launch %d, LaunchDryRun %d", len(d.specs), len(d.drySpecs))
		}
	})
	t.Run("empty reply still gets a reason", func(t *testing.T) {
		d := &dryLauncher{dryRes: agent.LaunchResult{State: "failed"}}
		rr := rigWithHost(t, d, chosen("node-2"))
		w := rr.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		if w.Code != 422 || decode(t, w)["reason"] != "dry run built no argv" {
			t.Errorf("%d %q", w.Code, w.Body.String())
		}
	})
	t.Run("launcher error with argv is not success", func(t *testing.T) {
		// A transport error never counts as a successful dry run, even if the
		// launcher also returned a partial result.
		d := &dryLauncher{dryRes: agent.LaunchResult{State: "failed", Argv: argv}, dryErr: errors.New("ssh: reset")}
		rr := rigWithHost(t, d, chosen("node-2"))
		w := rr.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		if w.Code != 502 || strings.Contains(w.Body.String(), "ssh: reset") {
			t.Errorf("%d %q", w.Code, w.Body.String())
		}
		if len(rr.store.releases) != 1 || rr.store.releases[0].Reason != "cancelled" {
			t.Errorf("releases %v", rr.store.releases)
		}
	})
	t.Run("nothing built", func(t *testing.T) {
		d := &dryLauncher{dryErr: errors.New("ssh: no route")}
		rr := rigWithHost(t, d, chosen("node-2"))
		w := rr.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		if w.Code != 502 || len(rr.store.releases) != 1 || rr.store.releases[0].Reason != "cancelled" {
			t.Errorf("%d %q %v", w.Code, w.Body.String(), rr.store.releases)
		}
	})
	t.Run("launcher without dry run support", func(t *testing.T) {
		l := &fakeLauncher{}
		rr := rigWithHost(t, l, chosen("node-2"))
		w := rr.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["dry_run"] = true }))
		if w.Code != 400 || strings.TrimSpace(w.Body.String()) != `{"error":"launcher does not support dry_run"}` {
			t.Errorf("%d %q", w.Code, w.Body.String())
		}
		if len(rr.store.order) != 0 || len(l.specs) != 0 {
			t.Error("a refused dry run must not create a placement or launch")
		}
	})
}

func TestRunValidation(t *testing.T) {
	tests := []struct {
		name string
		body any
	}{
		{"schema", runReq(func(m map[string]any) { m["schema"] = "fleet.run.v2" })},
		{"no schema", runReq(func(m map[string]any) { delete(m, "schema") })},
		{"kind", runReq(func(m map[string]any) { m["kind"] = "vm" })},
		{"empty cmd", runReq(func(m map[string]any) { m["cmd"] = []string{} })},
		{"no cmd", runReq(func(m map[string]any) { delete(m, "cmd") })},
		{"no holder", runReq(func(m map[string]any) { delete(m, "holder") })},
		{"blank holder", runReq(func(m map[string]any) { m["holder"] = "  " })},
		{"bad duration string", runReq(func(m map[string]any) { m["duration_estimate"] = "soon" })},
		{"bad duration type", runReq(func(m map[string]any) { m["duration_estimate"] = true })},
		{"bad json", `{"schema":`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := rigWithHost(t, &fakeLauncher{}, chosen("node-2"))
			w := r.do("POST", "/v1/run", addrNode1, tc.body)
			if w.Code != 400 {
				t.Errorf("code %d %q", w.Code, w.Body.String())
			}
			if len(r.store.order) != 0 || len(r.placer.reqs) != 0 {
				t.Error("invalid request reached the placer or store")
			}
			if len(r.evidence) != 0 {
				t.Error("evidence for a request that created nothing")
			}
		})
	}
}

func TestRunDurationEstimateForms(t *testing.T) {
	tests := []struct {
		name string
		v    any
		want time.Duration
	}{
		{"string", "4h", 4 * time.Hour},
		{"string compound", "1h30m", 90 * time.Minute},
		{"integer nanoseconds", int64(4 * time.Hour), 4 * time.Hour},
		{"null", nil, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
			w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["duration_estimate"] = tc.v }))
			if w.Code != 201 {
				t.Fatalf("%d %q", w.Code, w.Body.String())
			}
			if len(r.placer.reqs) != 1 || r.placer.reqs[0].DurationEst != tc.want {
				t.Errorf("placer saw %+v", r.placer.reqs)
			}
			if got := r.store.placements[r.store.order[0]].Request.DurationEst; got != tc.want {
				t.Errorf("stored duration %v", got)
			}
		})
	}
}

func TestRunEnvNotInReply(t *testing.T) {
	r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["env"] = map[string]string{"TOKEN_REF": "op://vault/item/field"}
	}))
	if strings.Contains(w.Body.String(), "op://") {
		t.Error("env echoed in the reply")
	}
}

func TestPlacementsList(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	for i, st := range []string{model.PlRunning, model.PlFailed, model.PlRunning} {
		id := string(rune('a'+i)) + "id"
		r.store.placements[id] = &model.Placement{PlacementID: id, Kind: "job", State: st, CreatedAt: t0}
		r.store.order = append(r.store.order, id)
	}
	list := func(q string) (int, []any) {
		w := r.do("GET", "/v1/placements"+q, addrNode2, nil)
		if w.Code != 200 {
			return w.Code, nil
		}
		b := decode(t, w)
		if b["schema"] != "fleet.placements.v1" {
			t.Errorf("schema %v", b["schema"])
		}
		return w.Code, b["placements"].([]any)
	}
	if code, ps := list(""); code != 200 || len(ps) != 3 {
		t.Errorf("all: %d %d", code, len(ps))
	}
	if code, ps := list("?state=running"); code != 200 || len(ps) != 2 {
		t.Errorf("running: %d %d", code, len(ps))
	}
	if code, ps := list("?state=RUNNING,FAILED&limit=2"); code != 200 || len(ps) != 2 {
		t.Errorf("limit: %d %d", code, len(ps))
	}
	for _, q := range []string{"?state=bogus", "?limit=0", "?limit=x"} {
		if code, _ := list(q); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	// An empty list is [] not null.
	r.store.placements, r.store.order = map[string]*model.Placement{}, nil
	w := r.do("GET", "/v1/placements", addrNode2, nil)
	if !strings.Contains(w.Body.String(), `"placements":[]`) {
		t.Errorf("empty: %q", w.Body.String())
	}
	_ = http.StatusOK
}

// TestPlacementsLimitCap pins the limit argument handed to Store.Placements:
// the default is 100 and anything above 500 is capped to 500.
func TestPlacementsLimitCap(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	tests := []struct {
		query string
		want  int
	}{
		{"", 100},
		{"?limit=7", 7},
		{"?limit=500", 500},
		{"?limit=501", 500},
		{"?limit=100000", 500},
	}
	var wantLimits []int
	for _, tc := range tests {
		if w := r.do("GET", "/v1/placements"+tc.query, addrNode2, nil); w.Code != 200 {
			t.Fatalf("%q: %d %q", tc.query, w.Code, w.Body.String())
		}
		wantLimits = append(wantLimits, tc.want)
	}
	if !reflect.DeepEqual(r.store.placementLimits, wantLimits) {
		t.Errorf("Placements limits %v, want %v", r.store.placementLimits, wantLimits)
	}
	// A rejected limit never reaches the store.
	for _, q := range []string{"?limit=0", "?limit=-3", "?limit=1.5"} {
		if w := r.do("GET", "/v1/placements"+q, addrNode2, nil); w.Code != 400 {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
	if len(r.store.placementLimits) != len(wantLimits) {
		t.Errorf("a rejected limit reached the store: %v", r.store.placementLimits)
	}
}

// TestAttachHintWholeString compares the hint as a whole string, so a missing
// space, a stray ".scope" or a wrong flag order fails.
func TestAttachHintWholeString(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	tests := []struct {
		id, kind, unit, state string
		want                  string // "" = no attach_hint key
	}{
		{"p1", "agent", "agent-p1", model.PlRunning, "tmux -L agent-p1 attach"},
		{"p2", "job", "job-p2.scope", model.PlRunning, "tmux -L job-p2 attach"},
		{"p3", "job", "", model.PlRunning, "tmux -L job-p3 attach"},
		{"p4", "agent", "agent-p4", model.PlExited, ""},
		{"p5", "agent", "agent-p5", model.PlStartUnknown, ""},
	}
	for _, tc := range tests {
		r.store.placements[tc.id] = &model.Placement{PlacementID: tc.id, Kind: tc.kind, Unit: tc.unit, State: tc.state, CreatedAt: t0}
		w := r.do("GET", "/v1/placements/"+tc.id, addrNode2, nil)
		if w.Code != 200 {
			t.Fatalf("%s: %d", tc.id, w.Code)
		}
		got, has := decode(t, w)["attach_hint"]
		if tc.want == "" {
			if has {
				t.Errorf("%s (%s): unexpected attach_hint %v", tc.id, tc.state, got)
			}
			continue
		}
		if s, _ := got.(string); s != tc.want {
			t.Errorf("%s: attach_hint %q, want %q", tc.id, s, tc.want)
		}
	}
}

// TestRunPlacerReceivesHandlerNow ticks the clock on every call: the handler
// reads it once, so the placer, the stored placement and the id all carry the
// first reading.
func TestRunPlacerReceivesHandlerNow(t *testing.T) {
	l := &fakeLauncher{res: agent.LaunchResult{State: "started"}}
	r := rigWithHost(t, l, chosen("node-2"))
	reads := 0
	r.srv.Now = func() time.Time {
		reads++
		return t0.Add(time.Duration(reads) * time.Second)
	}
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != 201 {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	if reads < 2 {
		t.Fatalf("clock read %d times; the test cannot tell the readings apart", reads)
	}
	id := onlyID(t, r)
	first := t0.Add(time.Second)
	if len(r.placer.nows) != 1 || !r.placer.nows[0].Equal(first) {
		t.Fatalf("Decide saw now %v, want %v", r.placer.nows, first)
	}
	stored := r.store.placements[id]
	if !stored.CreatedAt.Equal(first) || !stored.Decision.At.Equal(first) {
		t.Errorf("created_at %v decision.at %v, want %v", stored.CreatedAt, stored.Decision.At, first)
	}
	zeros := strings.NewReader(strings.Repeat("\x00", 10))
	if want := NewPlacementID(first, zeros)[:10]; id[:10] != want {
		t.Errorf("id time prefix %q, want %q", id[:10], want)
	}
}

// lockStore adds the optional RepoLocker to the fake store using the same
// rule as the real store: a non-terminal placement with a chosen host holds it.
type lockStore struct{ *fakeStore }

func (l lockStore) RepoLockHolder(_ context.Context, repo string, _ time.Time) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range l.order {
		p := l.placements[id]
		switch p.State {
		case model.PlFailed, model.PlExited, model.PlCancelled, model.PlPreempted:
			continue
		}
		if p.Request.LockRepo == repo && p.Decision.Chosen != "" {
			return id, nil
		}
	}
	return "", nil
}

func gateReq(repo string) map[string]any {
	return runReq(func(m map[string]any) { m["kind"] = "job"; m["lock_repo"] = repo })
}

func TestRunRepoLock(t *testing.T) {
	l := &fakeLauncher{res: agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: "x.scope", State: "started", StartedAt: t0, Pids: []int{42}}}
	r := rigWithHost(t, l, chosen("node-2"))
	r.srv.Store = lockStore{r.store}

	w1 := r.do("POST", "/v1/run", addrNode1, gateReq("repo-a"))
	if w1.Code != 201 {
		t.Fatalf("first gate: %d %s", w1.Code, w1.Body.String())
	}
	first := r.store.order[0]

	w2 := r.do("POST", "/v1/run", addrNode1, gateReq("repo-a"))
	if w2.Code != 409 {
		t.Fatalf("second gate on same repo: %d %s", w2.Code, w2.Body.String())
	}
	reason, _ := decode(t, w2)["reason"].(string)
	if !strings.Contains(reason, "lock:repo:repo-a") || !strings.Contains(reason, first) {
		t.Errorf("reason does not name the lock and holder: %q", reason)
	}
	if len(l.specs) != 1 {
		t.Errorf("launches = %d, want 1", len(l.specs))
	}

	// Different repo is placed.
	if w3 := r.do("POST", "/v1/run", addrNode1, gateReq("repo-b")); w3.Code == 409 {
		t.Fatalf("different repo refused: %s", w3.Body.String())
	}
	// No lock requested: not blocked.
	if w4 := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["kind"] = "job" })); w4.Code == 409 {
		t.Fatalf("unlocked request refused: %s", w4.Body.String())
	}

	// Lock frees when the holder ends.
	r.store.mu.Lock()
	r.store.placements[first].State = model.PlExited
	r.store.mu.Unlock()
	if w5 := r.do("POST", "/v1/run", addrNode1, gateReq("repo-a")); w5.Code == 409 {
		t.Fatalf("lock not freed after completion: %s", w5.Body.String())
	}
}

// A successful Stop RPC is not independent proof that all job processes have
// exited. Preemption stays disabled until policy, stop, settlement and requeue
// can be coordinated without bypassing the final placement decision.
type unsafePreemptionLauncher struct {
	dryLauncher
	stopErr error
}

func (l *unsafePreemptionLauncher) Stop(ctx context.Context, host model.Host, kind, id string) error {
	_ = l.fakeLauncher.Stop(ctx, host, kind, id)
	return l.stopErr
}

func TestRunRefusalNeverPreemptsExistingJobs(t *testing.T) {
	for _, scenario := range []string{"no free seat", "excluded host", "stale labels", "stale heartbeat", "invalid receipt", "repo lock", "dry run", "stop fails", "settlement fails"} {
		t.Run(scenario, func(t *testing.T) {
			l := &unsafePreemptionLauncher{stopErr: errors.New("stop uncertain")}
			r := rigWithHost(t, l, model.Decision{Reason: scenario})
			jobID := "01JTESTJOB00000000000000"
			slot := 0
			r.store.snaps[0].Leases = []model.Lease{{Hid: "node-2", SlotIndex: 0, PlacementID: jobID, Unit: "job-" + jobID + ".scope"}}
			r.store.snaps[0].Labels = map[string]model.Label{"cpu": {Axis: "cpu", Value: "perf"}}
			r.store.snaps[0].SeatsTotal, r.store.snaps[0].SeatsFree = 1, 0
			r.store.placements[jobID] = &model.Placement{
				PlacementID: jobID, Kind: agent.KindJob, Hid: "node-2", SlotIndex: &slot,
				Unit: "job-" + jobID + ".scope", State: model.PlRunning,
				Request: model.Request{Kind: agent.KindJob, Cmd: []string{"sleep", "100"}},
			}
			if scenario == "settlement fails" {
				r.store.releaseErr = errors.New("database unavailable")
			}
			request := runReq(func(m map[string]any) {
				m["classes"] = map[string]string{"cpu": "perf"}
				if scenario == "dry run" {
					m["dry_run"] = true
				}
			})
			w := r.do("POST", "/v1/run", addrNode1, request)
			if w.Code != http.StatusConflict {
				t.Fatalf("refused placement dispatched: %d %s", w.Code, w.Body.String())
			}
			if len(l.stopped) != 0 || len(l.specs) != 0 || len(l.drySpecs) != 0 || len(r.store.acquires) != 0 {
				t.Fatal("refused placement stopped, previewed, or dispatched a workload")
			}
			for _, release := range r.store.releases {
				if release.ID == jobID {
					t.Fatal("existing job was released")
				}
			}
			if r.store.placements[jobID].State != model.PlRunning || len(r.store.placements) != 2 {
				t.Fatal("existing job mutated or was requeued")
			}
		})
	}
}
