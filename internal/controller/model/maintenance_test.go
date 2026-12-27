package model

import (
	"testing"
	"time"
)

func TestMaintenanceWindowStateAndBlocks(t *testing.T) {
	now := time.Date(2026, 11, 13, 15, 0, 0, 0, time.UTC)
	m := MaintenanceWindow{ID: "mw-1", Hid: "node-2", Start: now.Add(2 * time.Hour), End: now.Add(3 * time.Hour), DrainLeadS: 600}
	if got := m.DrainAt(); !got.Equal(now.Add(110 * time.Minute)) {
		t.Fatalf("drain at %v", got)
	}
	for _, tc := range []struct {
		at    time.Duration
		state string
		block bool
	}{
		{0, MaintScheduled, true},
		{110*time.Minute - time.Nanosecond, MaintScheduled, true},
		{110 * time.Minute, MaintDraining, true},
		{2 * time.Hour, MaintActive, true},
		{3*time.Hour - time.Nanosecond, MaintActive, true},
		{3 * time.Hour, MaintEnded, false},
	} {
		at := now.Add(tc.at)
		if got := m.State(at); got != tc.state {
			t.Errorf("+%v: state %s, want %s", tc.at, got, tc.state)
		}
		if got := m.Blocks(at); got != tc.block {
			t.Errorf("+%v: blocks %v, want %v", tc.at, got, tc.block)
		}
		if m.Over(at) == (tc.state != MaintEnded) {
			t.Errorf("+%v: over %v", tc.at, m.Over(at))
		}
	}
	// The horizon: a window that starts exactly MaintenanceHorizon away does
	// not block yet; a nanosecond closer it does.
	far := m
	far.Start, far.End = now.Add(MaintenanceHorizon), now.Add(MaintenanceHorizon+time.Hour)
	if far.Blocks(now) {
		t.Error("window at the horizon blocks")
	}
	if !far.Blocks(now.Add(time.Nanosecond)) {
		t.Error("window inside the horizon does not block")
	}
	c := m
	c.CancelledAt = &now
	if c.Blocks(now) || c.State(now) != MaintCancelled || !c.Over(now) {
		t.Errorf("cancelled: blocks %v state %s over %v", c.Blocks(now), c.State(now), c.Over(now))
	}
	if got := MaintenanceDrainReason(m); got != "maintenance mw-1: " {
		t.Errorf("drain reason %q", got)
	}
}

func TestMaintenanceOverlaps(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 11, 13, h, 0, 0, 0, time.UTC) }
	w := func(hid string, a, b int) MaintenanceWindow {
		return MaintenanceWindow{Hid: hid, Start: at(a), End: at(b)}
	}
	for _, tc := range []struct {
		a, b MaintenanceWindow
		want bool
	}{
		{w("node-2", 1, 3), w("node-2", 2, 4), true},
		{w("node-2", 1, 3), w("node-2", 3, 4), false}, // adjacent
		{w("node-2", 1, 5), w("node-2", 2, 3), true},  // contains
		{w("node-2", 1, 3), w("node-3", 2, 4), false}, // other host
	} {
		if got := MaintenanceOverlaps(tc.a, tc.b); got != tc.want || MaintenanceOverlaps(tc.b, tc.a) != tc.want {
			t.Errorf("%v/%v: %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
