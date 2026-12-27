package api

import (
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// snapPlacer records the snapshots the run path hands the placer.
type snapPlacer struct{ snaps []model.HostSnapshot }

func (p *snapPlacer) Decide(snaps []model.HostSnapshot, _ model.Request, now time.Time) model.Decision {
	p.snaps = append([]model.HostSnapshot(nil), snaps...)
	return model.Decision{At: now, Reason: "test: nothing eligible"}
}

// TestRunSessionCount: /v1/run hands the placer each host's live session
// count from a fresh list, and nil for a stale one.
func TestRunSessionCount(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	sp := &snapPlacer{}
	r.srv.Placer = sp
	r.store.snaps = []model.HostSnapshot{
		{Host: model.Host{Hid: "node-2"}}, {Host: model.Host{Hid: "node-3"}}, {Host: model.Host{Hid: "node-4"}},
	}
	r.store.sessions = map[string][]model.Session{"node-2": make([]model.Session, 7), "node-3": make([]model.Session, 2)}
	r.store.stale = map[string]bool{"node-3": true}
	r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if len(sp.snaps) != 3 {
		t.Fatalf("placer saw %d snapshots", len(sp.snaps))
	}
	got := map[string]*int{}
	for _, s := range sp.snaps {
		got[s.Host.Hid] = s.LiveSessions
	}
	if got["node-2"] == nil || *got["node-2"] != 7 {
		t.Errorf("node-2 live sessions %v, want 7", got["node-2"])
	}
	if got["node-3"] != nil {
		t.Errorf("node-3 (stale list) live sessions %v, want nil", *got["node-3"])
	}
	if got["node-4"] == nil || *got["node-4"] != 0 {
		t.Errorf("node-4 (fresh, empty) live sessions %v, want 0", got["node-4"])
	}
}
