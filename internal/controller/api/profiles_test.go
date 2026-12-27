package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func profileSnap(hid, reg string, seats int) model.HostSnapshot {
	at := t0.Add(-5 * time.Second)
	v := t0.Add(-time.Hour)
	l := func(a, v string) model.Label { return model.Label{Axis: a, Value: v, ObservedAt: at} }
	return model.HostSnapshot{
		Host: model.Host{Hid: hid, RegistryName: reg, Tag: model.TagAgentHost, State: model.HostActive, VerifiedAt: &v, LastHeartbeat: &at},
		Labels: map[string]model.Label{
			"cpu": l("cpu", "perf"), "mem": l("mem", "xl"), "gpu": l("gpu", "none"),
			"host": l("host", "alwayson"), "net": l("net", "lan"), "st": l("st", "home,local"),
		},
		Load1: 1, NProc: 16, SeatsTotal: seats, SeatsFree: seats,
	}
}

func profileRig(t *testing.T) (*rig, *dryLauncher) {
	t.Helper()
	l := &dryLauncher{
		fakeLauncher: fakeLauncher{res: agent.LaunchResult{State: "started"}},
		dryRes:       agent.LaunchResult{Schema: agent.SchemaLaunch, State: "failed", Argv: []string{"systemd-run"}},
	}
	r := newRig(t, l)
	r.srv.Placer = realPlacer{}
	r.store.snaps = []model.HostSnapshot{profileSnap("node-1", "studio-host", 2), profileSnap("node-2", "studio-host-2", 2)}
	r.h = r.srv.Handler()
	return r, l
}

// The verify line: a dry-run profile=gate placement carries the expanded
// classes in placement.request.
func TestProfileGateDryRunRequestView(t *testing.T) {
	r, _ := profileRig(t)
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["profile"] = "gate"
		m["kind"] = "job"
		m["dry_run"] = true
		delete(m, "classes")
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	req, _ := decode(t, w)["request"].(map[string]any)
	cl, _ := req["classes"].(map[string]any)
	if req["profile"] != "gate" || len(cl) != 2 || cl["cpu"] != "std+" || cl["host"] != "alwayson" || req["preemptible"] != true {
		t.Errorf("request view %v", req)
	}
	if _, has := req["env"]; has {
		t.Errorf("request view echoes env")
	}
}

func TestProfileUnknownAndBackupAre400(t *testing.T) {
	for _, p := range []string{"bogus", "backup"} {
		r, _ := profileRig(t)
		w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["profile"] = p }))
		if w.Code != http.StatusBadRequest || len(r.store.order) != 0 {
			t.Errorf("profile %s: %d %q, placements %v", p, w.Code, w.Body.String(), r.store.order)
		}
		if strings.Contains(w.Body.String(), "bogus") {
			t.Errorf("refusal echoes the request value: %s", w.Body.String())
		}
	}
}

// interactive defaults prefer_hid to the caller's host: from studio-host-2
// it lands on node-2 although node-1 sorts first otherwise.
func TestProfileInteractivePrefersCaller(t *testing.T) {
	r, l := profileRig(t)
	w := r.do("POST", "/v1/run", addrNode2, runReq(func(m map[string]any) { m["profile"] = "interactive"; delete(m, "classes") }))
	if w.Code != http.StatusCreated {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	b := decode(t, w)
	if b["hid"] != "node-2" || len(l.specs) != 1 {
		t.Errorf("interactive from studio-host-2 placed on %v", b["hid"])
	}
	// control: without the profile the same caller lands on node-1 (hid order).
	r2, _ := profileRig(t)
	if b := decode(t, r2.do("POST", "/v1/run", addrNode2, runReq(func(m map[string]any) { delete(m, "classes") }))); b["hid"] != "node-1" {
		t.Errorf("control placed on %v, want node-1", b["hid"])
	}
}

// 4 seats in the fleet: the marathon cap is floor(0.7*4) = 2.
func TestProfileMarathonCap(t *testing.T) {
	r, _ := profileRig(t)
	marathon := func() map[string]any {
		return runReq(func(m map[string]any) { m["profile"] = "marathon"; delete(m, "classes") })
	}
	for i := 0; i < 2; i++ {
		if w := r.do("POST", "/v1/run", addrNode1, marathon()); w.Code != http.StatusCreated {
			t.Fatalf("marathon %d: %d %q", i+1, w.Code, w.Body.String())
		}
	}
	w := r.do("POST", "/v1/run", addrNode1, marathon())
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "quota: marathon cap 2 of 4 seats") {
		t.Fatalf("third marathon: %d %q", w.Code, w.Body.String())
	}
	if n := r.srv.rej.snapshot()["quota"]; n != 1 {
		t.Errorf("quota rejections %d, want 1 (class must be in accounting.RejectionClasses, not folded to other)", n)
	}
	// A non-marathon still places: the cap holds back marathons only.
	if w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { delete(m, "classes") })); w.Code != http.StatusCreated {
		t.Errorf("non-marathon after the cap: %d %q", w.Code, w.Body.String())
	}
}

func TestProfilePreprocessDryRunAndMissingObj(t *testing.T) {
	r, _ := profileRig(t)
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["profile"] = "preprocess"
		m["kind"] = "job"
		m["dry_run"] = true
		delete(m, "classes")
	}))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "missing obj") {
		t.Fatalf("without st=obj: %d %q", w.Code, w.Body.String())
	}
	r2, _ := profileRig(t)
	s0 := r2.store.snaps[0]
	s0.Labels["st"] = model.Label{Axis: "st", Value: "home,local,obj", ObservedAt: t0.Add(-5 * time.Second)}
	r2.store.snaps[0] = s0
	w2 := r2.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["profile"] = "preprocess"
		m["kind"] = "job"
		m["dry_run"] = true
		delete(m, "classes")
	}))
	if w2.Code != http.StatusOK {
		t.Fatalf("with st=obj: %d %q", w2.Code, w2.Body.String())
	}
	b := decode(t, w2)
	if b["hid"] != "node-1" {
		t.Errorf("placed on %v, want node-1", b["hid"])
	}
}
