package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestMaintenanceStore(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 13, 15, 0, 0, 0, time.UTC)
	at := func(h float64) time.Time { return now.Add(time.Duration(h * float64(time.Hour))) }
	win := func(id, hid string, a, b float64) model.MaintenanceWindow {
		return model.MaintenanceWindow{ID: id, Hid: hid, Start: at(a), End: at(b), Reason: "r " + id, DrainLeadS: 600, Notify: true, CreatedBy: "n", CreatedAt: now}
	}
	if err := st.AddMaintenance(ctx, win("a", "node-2", 1, 3)); err != nil {
		t.Fatal(err)
	}
	if err := st.AddMaintenance(ctx, win("b", "node-2", 2, 4)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("overlap: %v", err)
	}
	for _, w := range []model.MaintenanceWindow{win("c", "node-2", 3, 4), win("d", "node-3", 2, 4)} {
		if err := st.AddMaintenance(ctx, w); err != nil {
			t.Fatalf("%s: %v", w.ID, err)
		}
	}
	got, err := st.Maintenance(ctx, "a")
	if err != nil || !got.Start.Equal(at(1)) || !got.Notify || got.DrainLeadS != 600 || got.DrainedAt != nil || got.CancelledAt != nil {
		t.Fatalf("get: %v %+v", err, got)
	}
	if _, err := st.Maintenance(ctx, "zz"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	// Cancel: once, then bad state; unknown is not found. A cancelled window
	// stays open (its drain may still need releasing) and frees its slot.
	if err := st.CancelMaintenance(ctx, "a", "op", now); err != nil {
		t.Fatal(err)
	}
	if err := st.CancelMaintenance(ctx, "a", "op", now); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("cancel twice: %v", err)
	}
	if err := st.CancelMaintenance(ctx, "zz", "op", now); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("cancel unknown: %v", err)
	}
	if err := st.AddMaintenance(ctx, win("e", "node-2", 1, 2)); err != nil {
		t.Fatalf("slot of a cancelled window: %v", err)
	}
	open, err := st.OpenMaintenance(ctx)
	if err != nil || len(open) != 4 || open[0].ID != "a" || open[0].CancelledBy != "op" {
		t.Fatalf("open: %v %+v", err, open)
	}
	// Drain mark: first one counts.
	if err := st.MarkMaintenanceDrained(ctx, "c", at(2.9), true); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkMaintenanceDrained(ctx, "c", at(3), false); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.Maintenance(ctx, "c"); c.DrainedAt == nil || !c.DrainedAt.Equal(at(2.9)) || !c.DrainOwned {
		t.Fatalf("drain mark: %+v", c)
	}
	// Release closes it; cancel after release is bad state; the list keeps a
	// released window from since on.
	if err := st.ReleaseMaintenance(ctx, "c", at(4), "ended; host returned to active"); err != nil {
		t.Fatal(err)
	}
	if err := st.CancelMaintenance(ctx, "c", "op", at(5)); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("cancel released: %v", err)
	}
	if l, _ := st.MaintenanceWindows(ctx, at(4)); len(l) != 4 {
		t.Fatalf("list since release: %d", len(l))
	}
	if l, _ := st.MaintenanceWindows(ctx, at(4.1)); len(l) != 3 {
		t.Fatalf("list after release: %d", len(l))
	}
	if c, _ := st.Maintenance(ctx, "c"); c.ReleasedAt == nil || c.ReleaseNote != "ended; host returned to active" {
		t.Fatalf("released: %+v", c)
	}
	// Cap on open, uncancelled windows.
	open, _ = st.OpenMaintenance(ctx)
	n := 0
	for _, o := range open {
		if o.CancelledAt == nil {
			n++
		}
	}
	for i := 0; n < model.MaxOpenMaintenance; i++ {
		if err := st.AddMaintenance(ctx, win(fmt.Sprint("cap", i), fmt.Sprint("h", i), 10, 11)); err != nil {
			t.Fatal(err)
		}
		n++
	}
	if err := st.AddMaintenance(ctx, win("over", "hx", 10, 11)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("cap: %v", err)
	}
}
