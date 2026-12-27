package api

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestHeartbeatYoungRunningNotReleased: a heartbeat whose unit list predates a
// launch reports the new lease absent. A RUNNING placement started inside the
// grace is not ended (a gate job read EXITED almost immediately after it
// started while it ran on); one started at or past the grace, or with no
// start time, still is.
func TestHeartbeatYoungRunningNotReleased(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	young := t0.Add(-time.Second)
	old := t0.Add(-youngAbsenceGrace)
	r.store.placements["py"] = &model.Placement{PlacementID: "py", State: model.PlRunning, StartedAt: &young}
	r.store.placements["po"] = &model.Placement{PlacementID: "po", State: model.PlRunning, StartedAt: &old}
	r.store.placements["pn"] = &model.Placement{PlacementID: "pn", State: model.PlRunning}
	r.store.renew = model.RenewResult{Hid: "node-2", At: t0, Absent: []model.Lease{
		{Hid: "node-2", PlacementID: "py", Unit: "job-py"},
		{Hid: "node-2", PlacementID: "po", Unit: "job-po"},
		{Hid: "node-2", PlacementID: "pn", Unit: "job-pn"},
	}}
	w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0})
	if w.Code != 200 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	if want := []releaseCall{{"po", "unit_absent"}, {"pn", "unit_absent"}}; !reflect.DeepEqual(r.store.releases, want) {
		t.Fatalf("releases %v, want %v", r.store.releases, want)
	}
	var res model.RenewResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Outcomes[0] != (model.RenewOutcome{Unit: "job-py", PlacementID: "py", Verdict: "absent", Reason: "started under the absence grace"}) {
		t.Fatalf("young outcome %+v", res.Outcomes)
	}
}

// TestHeartbeatRefusedReceiptDoesNotFailHeartbeat: one receipt the store
// refuses for good (conflict, unknown placement) is acknowledged so the agent
// drops it, a receipt for a placement not launched yet is held (not
// acknowledged), and neither fails the heartbeat, which still renews. Before,
// any refusal answered 409/404 and no lease on the host renewed.
func TestHeartbeatRefusedReceiptDoesNotFailHeartbeat(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.jobExitErr = map[string]error{"bad-job": model.ErrConflict, "gone-job": model.ErrNotFound, "early-job": model.ErrBadState, "ok-job": nil}
	r.store.renew = model.RenewResult{Hid: "node-2", At: t0}
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0}
	for _, id := range []string{"bad-job", "gone-job", "early-job", "ok-job"} {
		hb.JobExits = append(hb.JobExits, accounting.ExitReceipt{Schema: accounting.ExitSchema, PlacementID: id, Unit: "job-" + id + ".scope", StartedAt: t0.Add(-time.Minute), EndedAt: t0, ExitCode: 1})
	}
	w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb)
	if w.Code != 200 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	if len(r.store.renewed) != 1 {
		t.Fatalf("heartbeat did not renew: %v", r.store.renewed)
	}
	var res model.RenewResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if want := []string{"bad-job", "gone-job", "ok-job"}; !reflect.DeepEqual(res.JobExitAcknowledged, want) {
		t.Fatalf("acknowledged %v, want %v", res.JobExitAcknowledged, want)
	}
	// A store failure that is not a refusal still fails the heartbeat.
	r.store.jobExitErr = map[string]error{}
	hb.JobExits = hb.JobExits[3:]
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code == 200 {
		t.Fatalf("store error answered 200: %q", w.Body.String())
	}
}
