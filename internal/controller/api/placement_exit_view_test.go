package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// live finding: a real job settled by its exit receipt held
// exit_code 0 and ended_at in fleet_placements, but GET /v1/placements/{id}
// showed neither, so every live gate read "EXITED, exit unknown". The view
// carries both; exit_code 0 must survive (a pointer, not an omitted zero).
func TestPlacementViewCarriesExitAndEnd(t *testing.T) {
	ended := time.Date(2026, 11, 15, 1, 47, 14, 0, time.UTC)
	for _, code := range []int{0, 7} {
		c := code
		p := model.Placement{
			PlacementID: "pl-x", Kind: "job", State: model.PlExited, Hid: "node-4",
			EndedAt: &ended, ExitCode: &c,
		}
		b, err := json.Marshal(placementView(p, "", nil, ""))
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		want := `"exit_code":` + map[int]string{0: "0", 7: "7"}[c]
		if !strings.Contains(s, want) || !strings.Contains(s, `"ended_at":"2026-11-15T01:47:14Z"`) {
			t.Fatalf("exit %d: view lacks %s or ended_at: %s", c, want, s)
		}
	}
	running := model.Placement{PlacementID: "pl-y", Kind: "agent", State: model.PlRunning, Hid: "node-3"}
	b, _ := json.Marshal(placementView(running, "", nil, ""))
	if s := string(b); strings.Contains(s, "exit_code") || strings.Contains(s, "ended_at") {
		t.Fatalf("a running placement shows an exit or end it does not have: %s", s)
	}
}
