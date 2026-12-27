package model

import (
	"testing"
	"time"
)

// TestMaintenanceBlocksRun: a declared runtime shrinks the horizon to
// runtime + MaintenanceBackfillMargin; 0 or a runtime past the
// horizon keeps MaintenanceHorizon; a started or cancelled window is
// unchanged.
func TestMaintenanceBlocksRun(t *testing.T) {
	now := time.Date(2026, 11, 13, 15, 0, 0, 0, time.UTC)
	m := MaintenanceWindow{ID: "mw-1", Hid: "node-2", Start: now.Add(2 * time.Hour), End: now.Add(3 * time.Hour)}
	for _, tc := range []struct {
		runtime time.Duration
		block   bool
	}{
		{0, true},
		{time.Hour, false},
		{2*time.Hour - MaintenanceBackfillMargin - time.Second, false},
		{2*time.Hour - MaintenanceBackfillMargin, false}, // ends exactly at Start
		{2*time.Hour - MaintenanceBackfillMargin + time.Second, true},
		{2 * time.Hour, true},
		{MaintenanceHorizon, true},
		{24 * time.Hour, true},
	} {
		if got := m.BlocksRun(now, tc.runtime); got != tc.block {
			t.Errorf("runtime %v: blocks %v, want %v", tc.runtime, got, tc.block)
		}
	}
	if !m.BlocksRun(now.Add(2*time.Hour), time.Minute) {
		t.Error("an active window must refuse even a 1-minute job")
	}
	if m.BlocksRun(now.Add(3*time.Hour), time.Minute) {
		t.Error("an ended window must not refuse")
	}
	c := m
	c.CancelledAt = &now
	if c.BlocksRun(now, 0) {
		t.Error("a cancelled window must not refuse")
	}
	far := MaintenanceWindow{Start: now.Add(MaintenanceHorizon), End: now.Add(MaintenanceHorizon + time.Hour)}
	if far.BlocksRun(now, 0) || far.BlocksRun(now, 24*time.Hour) {
		t.Error("a window at the horizon must not refuse")
	}
	if m.Blocks(now) != m.BlocksRun(now, 0) {
		t.Error("Blocks must equal BlocksRun with no runtime")
	}
}
