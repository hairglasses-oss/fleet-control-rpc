package api

import (
	"testing"
)

// TestRunMaxRuntime: max_runtime_s reaches the launch spec on a job and is a
// 400 on an agent or out of range, before any placement is created.
func TestRunMaxRuntime(t *testing.T) {
	for _, tc := range []struct {
		kind string
		n    int
	}{{"agent", 600}, {"job", 59}, {"job", 45001}} {
		l := &fakeLauncher{}
		r := rigWithHost(t, l, chosen("node-2"))
		w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["kind"], m["max_runtime_s"] = tc.kind, tc.n }))
		if w.Code != 400 || len(r.store.order) != 0 || len(l.specs) != 0 {
			t.Errorf("%s %d: code %d placements %v specs %d body %s", tc.kind, tc.n, w.Code, r.store.order, len(l.specs), w.Body.String())
		}
	}
	l := &fakeLauncher{}
	r := rigWithHost(t, l, chosen("node-2"))
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["kind"], m["max_runtime_s"] = "job", 600 }))
	if len(l.specs) != 1 || l.specs[0].RuntimeMaxS != 600 {
		t.Fatalf("code %d specs %+v body %s", w.Code, l.specs, w.Body.String())
	}
	if got := r.store.placements[onlyID(t, r)].Request.MaxRuntimeS; got != 600 {
		t.Errorf("stored request max_runtime_s %d", got)
	}
}
