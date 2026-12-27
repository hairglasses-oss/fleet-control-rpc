package api

import (
	"strings"
	"testing"
)

// TestRunGate: gate_repo + gate_head reach the launch spec on a job and are a
// 400 on an agent, with cwd, alone or malformed, before any placement.
func TestRunGate(t *testing.T) {
	sha := strings.Repeat("9e", 20)
	for name, mut := range map[string]func(m map[string]any){
		"agent": func(m map[string]any) { m["kind"], m["gate_repo"], m["gate_head"] = "agent", "/r", sha },
		"with cwd": func(m map[string]any) {
			m["kind"], m["gate_repo"], m["gate_head"], m["cwd"] = "job", "/r", sha, "/data/w"
		},
		"head alone": func(m map[string]any) { m["kind"], m["gate_head"] = "job", sha },
		"short head": func(m map[string]any) { m["kind"], m["gate_repo"], m["gate_head"] = "job", "/r", sha[:7] },
	} {
		l := &fakeLauncher{}
		r := rigWithHost(t, l, chosen("node-2"))
		w := r.do("POST", "/v1/run", addrNode1, runReq(mut))
		if w.Code != 400 || len(r.store.order) != 0 || len(l.specs) != 0 {
			t.Errorf("%s: code %d placements %v specs %d body %s", name, w.Code, r.store.order, len(l.specs), w.Body.String())
		}
	}
	l := &fakeLauncher{}
	r := rigWithHost(t, l, chosen("node-2"))
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["kind"], m["gate_repo"], m["gate_head"] = "job", "/srv/example/repo", sha
		delete(m, "cwd")
	}))
	if len(l.specs) != 1 || l.specs[0].GateRepo != "/srv/example/repo" || l.specs[0].GateHead != sha {
		t.Fatalf("code %d specs %+v body %s", w.Code, l.specs, w.Body.String())
	}
	if got := r.store.placements[onlyID(t, r)].Request.GateHead; got != sha {
		t.Errorf("stored request gate_head %q", got)
	}
}
