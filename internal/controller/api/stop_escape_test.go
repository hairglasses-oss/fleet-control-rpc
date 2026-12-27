package api

import (
	"context"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/launch"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// A v1 agent proves a stop from a units read, which cannot see a pane that
// escaped the placement slice. On a START_UNKNOWN placement (the state a
// cgroup-escape launch reports) a v1-fallback CONFIRMED is recorded UNKNOWN:
// the state and the seat stay, and nothing settles.
func TestStopV1FallbackOnStartUnknownIsUnknown(t *testing.T) {
	testStopV1FallbackPanesUnproven(t, model.PlStartUnknown)
}

// A LAUNCHING placement has not yet reported whether its panes stayed inside
// the slice, so a v1-fallback CONFIRMED is UNKNOWN there too.
func TestStopV1FallbackOnLaunchingIsUnknown(t *testing.T) {
	testStopV1FallbackPanesUnproven(t, model.PlLaunching)
}

func testStopV1FallbackPanesUnproven(t *testing.T, state string) {
	t.Helper()
	r := newQRig(t)
	r.host("node-1", 2)
	id := r.runPlacement(nil)
	if _, err := r.st.DB().Exec(`UPDATE fleet_placements SET state=? WHERE placement_id=?`, state, id); err != nil {
		t.Fatal(err)
	}
	seatsBefore := r.seatsFree("node-1")
	run := &seqRunner{
		outs: []string{"", `{"schema":"fleet.stop.v1","stopped":true}`, `[]`},
		errs: []error{exitCodeErr(t, 2), nil, nil},
	}
	r.srv.Launcher = &sshWithLaunch{SSH: &launch.SSH{Runner: run}, q: r.l}
	t.Cleanup(r.srv.WaitStops)
	if c, b := r.stop(addrNode1, id, nil); c != 202 {
		t.Fatalf("%d %v", c, b)
	}
	sb := r.waitStop(id)
	if sb.State != model.StopUnknown || sb.Mode != model.StopModeV1Fallback {
		t.Fatalf("block %+v", sb)
	}
	var found bool
	for _, st := range sb.Steps {
		if strings.Contains(st.Detail, "v1 agent cannot see escaped panes") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no escaped-panes detail in %+v", sb.Steps)
	}
	if p := r.get(id); p.State != state || r.seatsFree("node-1") != seatsBefore {
		t.Fatalf("state %s seats %d (was %d): a v1 stop settled a %s placement", p.State, r.seatsFree("node-1"), seatsBefore, state)
	}
	if rows, err := r.st.Ledger(context.Background(), 10); err != nil || len(rows) != 0 {
		t.Fatalf("ledger rows %v err %v for an unproven stop", rows, err)
	}
}
