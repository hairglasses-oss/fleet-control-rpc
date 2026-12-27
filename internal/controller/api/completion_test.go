package api

import (
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// OnJobExit fires once, on the receipt that first settles a job, with the
// placement as stored; a replayed or refused receipt does not fire it again.
func TestOnJobExitFiresOncePerSettlement(t *testing.T) {
	r, st := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	artifact := "https://artifacts.example/build.log"
	if w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["kind"] = "job"; m["artifact_url"] = artifact })); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	ps, _ := st.Placements(t.Context(), nil, 10)
	p := ps[0]
	r.srv.Now = func() time.Time { return t0.Add(time.Hour) }

	type call struct {
		p model.Placement
		r accounting.ExitReceipt
	}
	var calls []call
	r.srv.OnJobExit = func(p model.Placement, rc accounting.ExitReceipt) { calls = append(calls, call{p, rc}) }

	receipt := accounting.ExitReceipt{Schema: accounting.ExitSchema, PlacementID: p.PlacementID, Unit: p.Unit, StartedAt: t0, EndedAt: t0.Add(10 * time.Minute), ExitCode: 7, ArtifactURL: &artifact}
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: p.Hid, JobExits: []accounting.ExitReceipt{receipt}}
	addr := addrNode1
	if p.Hid == "node-2" {
		addr = addrNode2
	}
	// Control: before any receipt nothing has fired.
	if len(calls) != 0 {
		t.Fatalf("fired before a receipt: %d", len(calls))
	}
	for i := range 3 {
		if w := r.do("POST", "/v1/hosts/"+p.Hid+"/heartbeat", addr, hb); w.Code != 200 {
			t.Fatalf("receipt post %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	if len(calls) != 1 {
		t.Fatalf("OnJobExit fired %d times for one settlement, want 1", len(calls))
	}
	got := calls[0]
	if got.p.PlacementID != p.PlacementID || got.p.State != model.PlExited || got.p.ExitCode == nil || *got.p.ExitCode != 7 {
		t.Fatalf("placement passed %+v", got.p)
	}
	if got.p.Request.Holder != p.Request.Holder || got.p.Request.Holder == "" {
		t.Fatalf("holder %q, want the stored whois-derived holder %q", got.p.Request.Holder, p.Request.Holder)
	}
	if got.r.ExitCode != 7 || got.r.ArtifactURL == nil || *got.r.ArtifactURL != artifact {
		t.Fatalf("receipt passed %+v", got.r)
	}
	// A conflicting replay is refused (acknowledged as refused, heartbeat still
	// 200) and fires nothing.
	hb.JobExits[0].ExitCode = 0
	if w := r.do("POST", "/v1/hosts/"+p.Hid+"/heartbeat", addr, hb); w.Code != 200 || !strings.Contains(w.Body.String(), "job_exit_refused") {
		t.Fatalf("conflicting replay: %d %s", w.Code, w.Body.String())
	}
	if len(calls) != 1 {
		t.Fatalf("refused receipt fired OnJobExit: %d", len(calls))
	}
}
