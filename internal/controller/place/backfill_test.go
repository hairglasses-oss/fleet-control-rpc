package place

import (
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestEligibleMaintenanceBackfill: a job declaring a runtime that ends before
// the window (with margin) is placed; one that would overlap is refused with
// cause maintenance.
func TestEligibleMaintenanceBackfill(t *testing.T) {
	snap := snapOf("node-2")
	m := model.MaintenanceWindow{ID: "mw-x", Hid: "node-2", Start: t0.Add(4 * time.Hour), End: t0.Add(5 * time.Hour)}
	snap.Maintenance = &m
	req := model.Request{Kind: "job", Classes: map[string]string{"mem": "xl"}}
	if c := Eligible(snap, req, t0, okReceipt("node-2")); c.Eligible || c.Cause != "maintenance" {
		t.Fatalf("undeclared runtime: %+v", c)
	}
	req.MaxRuntimeS = int((3 * time.Hour) / time.Second)
	if c := Eligible(snap, req, t0, okReceipt("node-2")); !c.Eligible {
		t.Fatalf("3 h job before a window 4 h out: %+v", c)
	}
	req.MaxRuntimeS = int((4*time.Hour - model.MaintenanceBackfillMargin + time.Second) / time.Second)
	if c := Eligible(snap, req, t0, okReceipt("node-2")); c.Eligible || c.Cause != "maintenance" {
		t.Fatalf("job ending inside the margin: %+v", c)
	}
}
