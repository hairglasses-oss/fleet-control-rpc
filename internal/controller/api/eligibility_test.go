package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestEligibilityHasNoPlacementEffects(t *testing.T) {
	d := newDrainProof(t, 0)
	before := len(d.launcher.specs)
	body := runReq(func(m map[string]any) { m["schema"] = eligibilitySchema })
	check := func(hid string, eligible bool) {
		t.Helper()
		w := d.r.do("POST", "/v2/hosts/"+hid+"/eligibility", addrNode1, body)
		var reply struct {
			Schema     string
			HID        string
			Eligible   *bool
			Authorized *bool `json:"execution_authorized"`
			Candidates []model.Candidate
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Schema != eligibilitySchema || reply.HID != hid || reply.Eligible == nil || *reply.Eligible != eligible || reply.Authorized == nil || *reply.Authorized {
			t.Fatalf("eligibility %s: %d %s", hid, w.Code, w.Body.String())
		}
		for _, c := range reply.Candidates {
			if c.Hid != hid {
				t.Fatalf("unexpected candidate %s", c.Hid)
			}
		}
	}
	if w := d.r.do("POST", "/v2/hosts/node-2/eligibility", addrMobile, body); w.Code != 403 {
		t.Fatalf("mobile caller: %d", w.Code)
	}
	d.r.srv.Store = struct {
		model.Store
		Halter
	}{d.st, d.st}
	if w := d.r.do("POST", "/v2/hosts/node-2/eligibility", addrNode1, body); w.Code != 503 {
		t.Fatalf("missing maintenance observation: %d", w.Code)
	}
	d.r.srv.Store = d.st
	check("node-2", true)
	if err := d.st.EnsureHost(context.Background(), model.RegistryHost{Hid: "node-3", RegistryName: "studio-host-3", SSHAlias: "node-3", Platform: "linux"}, t0); err != nil {
		t.Fatal(err)
	}
	check("node-3", false)
	check("node-2", true)
	check("unregistered", false)
	for _, path := range []string{"/v1/run", "/v1/hosts/node-2/eligibility"} {
		w := d.r.do("POST", path, addrNode1, body)
		if w.Code != 400 && w.Code != 404 {
			t.Fatalf("legacy path %s: %d", path, w.Code)
		}
	}
	body["prefer_hid"] = "node-1"
	if w := d.r.do("POST", "/v2/hosts/node-2/eligibility", addrNode1, body); w.Code != 400 {
		t.Fatalf("conflicting preference: %d", w.Code)
	}
	delete(body, "prefer_hid")
	body["max_wait_s"] = 60
	if w := d.r.do("POST", "/v2/hosts/node-2/eligibility", addrNode1, body); w.Code != 400 {
		t.Fatalf("queue: %d", w.Code)
	}
	delete(body, "max_wait_s")
	window := model.MaintenanceWindow{ID: "eligibility-window", Hid: "node-2", Start: t0, End: t0.Add(time.Hour), CreatedAt: t0, Reason: "test", CreatedBy: "fixture"}
	if err := d.st.AddMaintenance(context.Background(), window); err != nil {
		t.Fatal(err)
	}
	check("node-2", false)
	if err := d.st.CancelMaintenance(context.Background(), window.ID, "fixture", t0); err != nil {
		t.Fatal(err)
	}
	check("node-2", true)
	if w := d.r.do("POST", "/v1/hosts/node-2/drain", addrNode1, map[string]any{"reason": "test"}); w.Code != 200 {
		t.Fatalf("drain: %d", w.Code)
	}
	check("node-2", false)
	ps, err := d.st.Placements(context.Background(), nil, 10)
	if err != nil || len(ps) != 1 || ps[0].PlacementID != d.pid || len(d.launcher.specs) != before {
		t.Fatalf("placement/launch changed after observation: %v %v", ps, err)
	}
}
