package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// haltStore adds the optional Halter to the fake store.
type haltStore struct {
	*fakeStore
	mu      sync.Mutex
	rec     *model.HaltRecord
	readErr error
}

func (h *haltStore) HaltState(context.Context) (*model.HaltRecord, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readErr != nil {
		return nil, h.readErr
	}
	if h.rec == nil {
		return nil, nil
	}
	c := *h.rec
	return &c, nil
}

func (h *haltStore) RaiseHalt(_ context.Context, rec model.HaltRecord) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rec = &rec
	return nil
}

func (h *haltStore) ClearHalt(_ context.Context, by string, at time.Time) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.rec.Active(at) {
		return false, nil
	}
	h.rec.ClearedAt, h.rec.ClearedBy = &at, by
	return true, nil
}

func haltRig(t *testing.T) (*rig, *haltStore) {
	r := newRig(t, &fakeLauncher{})
	hs := &haltStore{fakeStore: r.store}
	r.srv.Store = hs
	return r, hs
}

type haltReply struct {
	Schema            string            `json:"schema"`
	Halted            bool              `json:"halted"`
	Reason            string            `json:"reason"`
	RaisedBy          string            `json:"raised_by"`
	ExpiresAt         *time.Time        `json:"expires_at"`
	RemainingS        *int64            `json:"remaining_s"`
	Last              *model.HaltRecord `json:"last"`
	Cleared           *bool             `json:"cleared"`
	FleetSteer        *steerHalt        `json:"fleet_steer_halt"`
	PlacementsRefused bool              `json:"placements_refused"`
}

func haltCall(t *testing.T, r *rig, method, remote string, body any, want int) haltReply {
	t.Helper()
	w := r.do(method, "/v1/halt", remote, body)
	if w.Code != want {
		t.Fatalf("%s /v1/halt from %s: code %d, want %d: %s", method, remote, w.Code, want, w.Body.String())
	}
	var out haltReply
	if want == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestHaltStopsNewPlacementsOnly(t *testing.T) {
	r, _ := haltRig(t)
	if got := haltCall(t, r, "GET", addrMobile, nil, 200); got.Halted || got.Last != nil || got.Schema != SchemaHalt {
		t.Fatalf("fresh: %+v", got)
	}
	got := haltCall(t, r, "POST", addrNode1, map[string]any{"reason": "drill", "ttl_s": 600}, 200)
	if !got.Halted || got.Reason != "drill" || got.RaisedBy == "" || got.RemainingS == nil || *got.RemainingS != 600 {
		t.Fatalf("raise: %+v", got)
	}

	before := len(r.store.placements)
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "HALTED: drill (until 2026-11-08T01:40:00Z)") {
		t.Fatalf("run while halted: %d %s", w.Code, w.Body.String())
	}
	if len(r.store.placements) != before || len(r.evidence) != 0 {
		t.Fatalf("a halted run recorded something: placements %d->%d evidence %d", before, len(r.store.placements), len(r.evidence))
	}

	// Reads, heartbeats and drains still work.
	if w := r.do("GET", "/v1/hosts", addrMobile, nil); w.Code != 200 {
		t.Fatalf("GET /v1/hosts while halted: %d", w.Code)
	}
	r.store.renew = model.RenewResult{Hid: "node-2", At: t0}
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0}
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		t.Fatalf("heartbeat while halted: %d %s", w.Code, w.Body.String())
	}

	// Expiry by clock: no timer, the next read sees it ended.
	r.srv.Now = func() time.Time { return t0.Add(600 * time.Second) }
	got = haltCall(t, r, "GET", addrMobile, nil, 200)
	if got.Halted || got.Last == nil || got.Last.Reason != "drill" {
		t.Fatalf("after expiry: %+v", got)
	}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code == 503 {
		t.Fatalf("run after expiry still refused: %s", w.Body.String())
	}
}

func TestHaltClear(t *testing.T) {
	r, _ := haltRig(t)
	haltCall(t, r, "POST", addrNode1, map[string]any{"reason": "drill", "ttl_s": 600}, 200)
	got := haltCall(t, r, "DELETE", addrNode1, nil, 200)
	if got.Halted || got.Cleared == nil || !*got.Cleared || got.Last == nil || got.Last.ClearedAt == nil {
		t.Fatalf("clear: %+v", got)
	}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code == 503 {
		t.Fatalf("run after clear refused: %s", w.Body.String())
	}
	if got := haltCall(t, r, "DELETE", addrNode1, nil, 200); got.Cleared == nil || *got.Cleared {
		t.Fatalf("second clear: %+v", got)
	}
}

func TestHaltRefusals(t *testing.T) {
	r, hs := haltRig(t)
	for _, b := range []any{
		map[string]any{"ttl_s": 600},
		map[string]any{"reason": "", "ttl_s": 600},
		map[string]any{"reason": "x\x01", "ttl_s": 600},
		map[string]any{"reason": strings.Repeat("r", 201), "ttl_s": 600},
		map[string]any{"reason": "drill"},
		map[string]any{"reason": "drill", "ttl_s": 59},
		map[string]any{"reason": "drill", "ttl_s": 86401},
	} {
		haltCall(t, r, "POST", addrNode1, b, 400)
	}
	// The same callers as drain: a mobile node may not raise or clear.
	drain := r.do("POST", "/v1/hosts/node-2/drain", addrMobile, map[string]any{"reason": "x"})
	haltCall(t, r, "POST", addrMobile, map[string]any{"reason": "drill", "ttl_s": 600}, drain.Code)
	haltCall(t, r, "DELETE", addrMobile, nil, drain.Code)
	if hs.rec != nil {
		t.Fatal("a refused raise stored a HALT")
	}

	// Store read failure: cannot determine, must deny.
	hs.readErr = errors.New("disk")
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 503 || !strings.Contains(w.Body.String(), "HALT state unknown") {
		t.Fatalf("run with unreadable HALT: %d %s", w.Code, w.Body.String())
	}
	haltCall(t, r, "GET", addrMobile, nil, 503)
}

func TestHaltRoutesWithoutHalter(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	if w := r.do("GET", "/v1/halt", addrMobile, nil); w.Code != 501 {
		t.Fatalf("GET without a Halter: %d", w.Code)
	}
}

// TestFleetSteerHaltFile: the harness HALT file on the controller host stops
// /v1/run too, shows in GET /v1/halt, and DELETE /v1/halt never removes it.
func TestFleetSteerHaltFile(t *testing.T) {
	r, _ := haltRig(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "HALT")
	r.srv.FleetSteerHaltFile = path

	got := haltCall(t, r, "GET", addrMobile, nil, 200)
	if got.FleetSteer == nil || got.FleetSteer.State != "clear" || got.PlacementsRefused {
		t.Fatalf("absent file: %+v", got)
	}
	if err := os.WriteFile(path, []byte(`{"reason":"quota wall","at":"2026-11-08T01:00:00Z","by":"hg-fleet-halt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w := r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "HALTED by fleet-steer HALT file "+path+": quota wall") {
		t.Fatalf("run with steer HALT: %d %s", w.Code, w.Body.String())
	}
	got = haltCall(t, r, "GET", addrMobile, nil, 200)
	if got.Halted || !got.PlacementsRefused || got.FleetSteer.State != "halted" || got.FleetSteer.Reason != "quota wall" || got.FleetSteer.By != "hg-fleet-halt" {
		t.Fatalf("GET with steer HALT: %+v", got)
	}
	haltCall(t, r, "DELETE", addrNode1, nil, 200)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("DELETE /v1/halt touched the fleet-steer HALT file: %v", err)
	}
	// A file that is not JSON still halts: its existence is the HALT.
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 503 {
		t.Fatalf("non-JSON steer HALT: %d", w.Code)
	}
	// Unreadable path: cannot determine, must deny.
	r.srv.FleetSteerHaltFile = filepath.Join(path, "below-a-file")
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 503 || !strings.Contains(w.Body.String(), "HALT state unknown") {
		t.Fatalf("unreadable steer HALT: %d %s", w.Code, w.Body.String())
	}
	if got := haltCall(t, r, "GET", addrMobile, nil, 200); got.FleetSteer.State != "unknown" || !got.PlacementsRefused {
		t.Fatalf("GET with unreadable steer HALT: %+v", got)
	}
	// Removed again: placements resume.
	r.srv.FleetSteerHaltFile = path
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code == 503 {
		t.Fatalf("run after the file was removed: %s", w.Body.String())
	}
}
