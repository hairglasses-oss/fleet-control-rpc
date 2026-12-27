package probe

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

var fixedNow = func() time.Time { return time.Date(2026, 11, 7, 17, 30, 0, 0, time.UTC) }

// TestCollectNeverFails: a source with nothing in it yields a valid report whose
// every axis is unknown. Unknown is the third outcome and it denies placement.
func TestCollectNeverFails(t *testing.T) {
	r := Collect(context.Background(), FixtureSource{Dir: t.TempDir()}, Options{Now: fixedNow, Hostname: "empty"})
	if r.Schema != Schema || r.Host != "empty" {
		t.Fatalf("bad header: %+v", r)
	}
	if len(r.Labels) != 6 {
		t.Fatalf("want 6 axes, got %d", len(r.Labels))
	}
	for _, l := range r.Labels {
		if l.State != StateUnknown || l.Value != "" {
			t.Errorf("axis %s: empty source must read unknown, got %+v", l.Axis, l)
		}
	}
	if r.Seats.State != StateUnknown || r.Seats.Count != 0 {
		t.Errorf("seats on empty source must be unknown with count 0, got %+v", r.Seats)
	}
	if len(r.LabelMap()) != 0 {
		t.Errorf("LabelMap must omit unknowns, got %v", r.LabelMap())
	}
	if _, err := json.Marshal(r); err != nil {
		t.Fatal(err)
	}
}

func TestFixtureSourceRun(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, dir+"/cmd/tailscale.status.out", `{"ok":true}`)
	mustWrite(t, dir+"/cmd/nvidia-smi.err", "")
	src := FixtureSource{Dir: dir}
	if b, err := src.Run(context.Background(), "/usr/bin/tailscale", "status", "--json"); err != nil || string(b) != `{"ok":true}` {
		t.Fatalf("arg-qualified fixture: %q %v", b, err)
	}
	if _, err := src.Run(context.Background(), "nvidia-smi"); err == nil {
		t.Fatal(".err fixture must fail the command")
	}
	if _, err := src.Run(context.Background(), "upower"); err == nil {
		t.Fatal("missing fixture must fail, never return empty success")
	}
}

func TestRealSourceNoExec(t *testing.T) {
	if _, err := (RealSource{NoExec: true}).Run(context.Background(), "true"); err != ErrNoExec {
		t.Fatalf("NoExec must refuse: %v", err)
	}
}
