package place

import (
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestEligibleMaintenance: a blocking window refuses the host with cause
// maintenance (even when the request names the host); one beyond the horizon
// or cancelled does not.
func TestEligibleMaintenance(t *testing.T) {
	req := model.Request{Kind: "agent", Classes: map[string]string{"mem": "xl"}}
	snap := snapOf("node-2")
	if c := Eligible(snap, req, t0, okReceipt("node-2")); !c.Eligible {
		t.Fatalf("control: %+v", c)
	}
	m := model.MaintenanceWindow{ID: "mw-x", Hid: "node-2", Start: t0.Add(4 * time.Hour), End: t0.Add(5 * time.Hour)}
	snap.Maintenance = &m
	c := Eligible(snap, req, t0, okReceipt("node-2"))
	if c.Eligible || c.Cause != "maintenance" || !strings.Contains(strings.Join(c.Reasons, ";"), "maintenance mw-x from 2026-11-08T07:00:00Z to 2026-11-08T08:00:00Z") {
		t.Fatalf("blocking window: %+v", c)
	}
	req.PreferHid = "node-2"
	if c := Eligible(snap, req, t0, okReceipt("node-2")); c.Eligible || c.Cause != "maintenance" {
		t.Fatalf("PreferHid is not exempt: %+v", c)
	}
	far := m
	far.Start, far.End = t0.Add(model.MaintenanceHorizon), t0.Add(model.MaintenanceHorizon+time.Hour)
	snap.Maintenance = &far
	if c := Eligible(snap, req, t0, okReceipt("node-2")); !c.Eligible {
		t.Fatalf("window at the horizon: %+v", c)
	}
	cancelled := m
	cancelled.CancelledAt = ptr(t0)
	snap.Maintenance = &cancelled
	if c := Eligible(snap, req, t0, okReceipt("node-2")); !c.Eligible {
		t.Fatalf("cancelled window: %+v", c)
	}
}
