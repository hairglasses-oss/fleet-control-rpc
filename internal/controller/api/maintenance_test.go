package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// mrig is a real-store rig with the real placer and a movable clock.
type mrig struct {
	*rig
	st    *store.Store
	clock time.Time
}

func newMRig(t *testing.T) *mrig {
	t.Helper()
	r, st := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	m := &mrig{rig: r, st: st, clock: t0}
	r.srv.Now = func() time.Time { return m.clock }
	r.srv.Placer = realPlacer{}
	r.srv.Rand = nil // crypto/rand: the rig's fixed bytes would give two windows booked at one instant one id
	m.beat()
	return m
}

func (m *mrig) beat() {
	m.t.Helper()
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", NProc: 8}
	if w := m.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		m.t.Fatalf("heartbeat: %d %s", w.Code, w.Body.String())
	}
}

// at moves the clock, keeps the host's heartbeat fresh and runs one tick.
func (m *mrig) at(d time.Duration) {
	m.t.Helper()
	m.clock = t0.Add(d)
	m.beat()
	m.srv.MaintenanceTick(context.Background())
}

// relabel publishes fresh labels at the current clock (they go stale after
// three probe cycles, and the lifecycle test moves the clock by hours).
func (m *mrig) relabel() {
	m.t.Helper()
	ob := func(axis, v string) probe.Label { return probe.Label{Axis: axis, Value: v, State: probe.StateObserved} }
	rep := agent.HostReport{
		Schema: agent.SchemaHost, Hid: "node-2", Tag: model.TagAgentHost,
		Report: probe.Report{
			Schema: probe.Schema, Host: "node-2", ObservedAt: m.clock, Seats: probe.Seats{Count: 2},
			Labels: []probe.Label{ob("cpu", "std"), ob("mem", "l"), ob("gpu", "none"), ob("host", "alwayson"), ob("net", "direct"), ob("st", "local,home")},
		},
	}
	if err := m.st.ApplyHostReport(context.Background(), rep, m.clock); err != nil {
		m.t.Fatal(err)
	}
}

func (m *mrig) host() model.Host {
	m.t.Helper()
	h, err := m.st.Host(context.Background(), "node-2")
	if err != nil {
		m.t.Fatal(err)
	}
	return h
}

func (m *mrig) book(body map[string]any, want int) maintenanceView {
	m.t.Helper()
	w := m.do("POST", "/v1/maintenance", addrNode1, body)
	if w.Code != want {
		m.t.Fatalf("book %v: %d %s, want %d", body, w.Code, w.Body.String(), want)
	}
	var v maintenanceView
	if want == 201 {
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			m.t.Fatal(err)
		}
	}
	return v
}

func (m *mrig) window(id string) model.MaintenanceWindow {
	m.t.Helper()
	w, err := m.st.Maintenance(context.Background(), id)
	if err != nil {
		m.t.Fatal(err)
	}
	return w
}

func wbody(start, end time.Duration, mut func(map[string]any)) map[string]any {
	b := map[string]any{
		"hid": "node-2", "start": t0.Add(start).Format(time.RFC3339), "end": t0.Add(end).Format(time.RFC3339),
		"reason": "kernel update", "drain_lead_s": 600,
	}
	if mut != nil {
		mut(b)
	}
	return b
}

func TestMaintenanceHorizonIsScopeBackstop(t *testing.T) {
	if model.MaintenanceHorizon != agent.ScopeRuntimeMax {
		t.Fatalf("MaintenanceHorizon %v != agent.ScopeRuntimeMax %v", model.MaintenanceHorizon, agent.ScopeRuntimeMax)
	}
}

// TestMaintenanceWindowLifecycle: booking rules; a booked window refuses
// placements on its host (cause maintenance, counted, transient for the
// queue); the tick drains the host at drain time and returns it to active at
// the end, after which placement works again.
func TestMaintenanceWindowLifecycle(t *testing.T) {
	m := newMRig(t)
	if w := m.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 201 {
		t.Fatalf("control run: %d %s", w.Code, w.Body.String())
	}
	if w := m.do("POST", "/v1/maintenance", addrMobile, wbody(2*time.Hour, 3*time.Hour, nil)); w.Code != 403 {
		t.Fatalf("mobile may not book: %d", w.Code)
	}
	for name, b := range map[string]map[string]any{
		"past start":   wbody(-2*time.Minute, time.Hour, nil),
		"end <= start": wbody(2*time.Hour, 2*time.Hour, nil),
		"too long":     wbody(time.Hour, 8*24*time.Hour, nil),
		"too far":      wbody(31*24*time.Hour, 32*24*time.Hour, nil),
		"no reason":    wbody(time.Hour, 2*time.Hour, func(b map[string]any) { b["reason"] = " " }),
		"lead":         wbody(time.Hour, 2*time.Hour, func(b map[string]any) { b["drain_lead_s"] = 86401 }),
		"neg lead":     wbody(time.Hour, 2*time.Hour, func(b map[string]any) { b["drain_lead_s"] = -1 }),
		"time format":  wbody(time.Hour, 2*time.Hour, func(b map[string]any) { b["start"] = "tomorrow" }),
	} {
		if w := m.do("POST", "/v1/maintenance", addrNode1, b); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	m.book(wbody(time.Hour, 2*time.Hour, func(b map[string]any) { b["hid"] = "nope" }), 404)

	v := m.book(wbody(2*time.Hour, 3*time.Hour, nil), 201)
	if v.State != model.MaintScheduled || !v.Blocking || !v.Notify || v.DrainLeadS != 600 || !strings.HasPrefix(v.ID, "mw-") ||
		!v.BlocksFrom.Equal(t0.Add(2*time.Hour-model.MaintenanceHorizon)) || !v.DrainAt.Equal(t0.Add(110*time.Minute)) {
		t.Fatalf("booked: %+v", v)
	}
	if w := m.do("POST", "/v1/maintenance", addrNode1, wbody(150*time.Minute, 4*time.Hour, nil)); w.Code != 409 || !strings.Contains(w.Body.String(), "overlaps maintenance "+v.ID) {
		t.Fatalf("overlap: %d %s", w.Code, w.Body.String())
	}
	adj := m.book(wbody(3*time.Hour, 4*time.Hour, nil), 201)
	if w := m.do("DELETE", "/v1/maintenance/"+adj.ID, addrMobile, nil); w.Code != 403 {
		t.Fatalf("mobile cancel: %d", w.Code)
	}
	if w := m.do("DELETE", "/v1/maintenance/"+adj.ID, addrNode1, nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"cancelled"`) {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}
	if w := m.do("DELETE", "/v1/maintenance/"+adj.ID, addrNode1, nil); w.Code != 409 {
		t.Fatalf("cancel twice: %d", w.Code)
	}
	if w := m.do("DELETE", "/v1/maintenance/mw-nope", addrNode1, nil); w.Code != 404 {
		t.Fatalf("cancel unknown: %d", w.Code)
	}

	// Placement is refused now: the window starts within the backstop.
	before := m.srv.rej.snapshot()["maintenance"]
	w := m.do("POST", "/v1/run", addrNode1, runReq(nil))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "maintenance "+v.ID) {
		t.Fatalf("run inside the horizon: %d %s", w.Code, w.Body.String())
	}
	if got := m.srv.rej.snapshot()["maintenance"]; got != before+1 {
		t.Fatalf("rejections maintenance %d -> %d", before, got)
	}
	q := m.do("POST", "/v1/run", addrNode1, runReq(func(r map[string]any) { r["max_wait_s"] = 86400 }))
	if q.Code != 202 || !strings.Contains(q.Body.String(), `"state":"QUEUED"`) {
		t.Fatalf("queued run is a transient miss: %d %s", q.Code, q.Body.String())
	}

	doc := getDoc(t, m.rig, "/v1/maintenance", addrMobile, 200)
	if doc["schema"] != SchemaMaintenanceList || doc["horizon_h"] != 12.5 || len(doc["windows"].([]any)) != 2 {
		t.Fatalf("list: %v", doc)
	}
	one := getDoc(t, m.rig, "/v1/maintenance/"+v.ID, addrMobile, 200)
	if one["schema"] != SchemaMaintenance || one["hid"] != "node-2" || one["state"] != model.MaintScheduled {
		t.Fatalf("get: %v", one)
	}
	if w := m.do("GET", "/v1/maintenance?x=1", addrMobile, nil); w.Code != 400 {
		t.Fatalf("unknown param: %d", w.Code)
	}

	// Before drain time nothing changes; the cancelled window is released.
	m.at(time.Hour)
	if h := m.host(); h.State != model.HostActive {
		t.Fatalf("before drain: %s", h.State)
	}
	if a := m.window(adj.ID); a.ReleasedAt == nil || a.ReleaseNote != "cancelled before any drain" {
		t.Fatalf("cancelled window: %+v", a)
	}
	// Drain time: the host drains with the window's reason, once.
	m.at(110 * time.Minute)
	h := m.host()
	if h.State != model.HostDraining || h.StateReason != "maintenance "+v.ID+": kernel update" {
		t.Fatalf("at drain time: %s %q", h.State, h.StateReason)
	}
	if mw := m.window(v.ID); mw.DrainedAt == nil || !mw.DrainOwned {
		t.Fatalf("drain mark: %+v", mw)
	}
	since := h.StateSince
	m.at(150 * time.Minute)
	if h := m.host(); h.State != model.HostDraining || !h.StateSince.Equal(since) {
		t.Fatalf("mid window: %s since %v (was %v)", h.State, h.StateSince, since)
	}
	// End: back to active, released, placement works again.
	m.at(3 * time.Hour)
	if h := m.host(); h.State != model.HostActive || h.StateReason != "maintenance "+v.ID+" ended" {
		t.Fatalf("after the window: %s %q", h.State, h.StateReason)
	}
	if mw := m.window(v.ID); mw.ReleasedAt == nil || mw.ReleaseNote != "ended; host returned to active" || mw.State(m.clock) != model.MaintEnded {
		t.Fatalf("released: %+v", mw)
	}
	m.relabel()
	if w := m.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 201 {
		t.Fatalf("run after the window: %d %s", w.Code, w.Body.String())
	}
}

// TestMaintenanceDrainOwnership: the window never undoes a drain it did not
// make (a host already draining, or re-drained by a person in between); a
// cancel after the drain returns the host at the next tick; a host that is
// offline at drain time is drained when it turns active, logged once.
func TestMaintenanceDrainOwnership(t *testing.T) {
	t.Run("already draining", func(t *testing.T) {
		m := newMRig(t)
		v := m.book(wbody(time.Hour, 2*time.Hour, nil), 201)
		if w := m.do("POST", "/v1/hosts/node-2/drain", addrNode1, map[string]any{"reason": "person"}); w.Code != 200 {
			t.Fatalf("drain: %d", w.Code)
		}
		m.at(55 * time.Minute)
		if mw := m.window(v.ID); mw.DrainedAt == nil || mw.DrainOwned {
			t.Fatalf("foreign drain mark: %+v", mw)
		}
		m.at(2 * time.Hour)
		if h := m.host(); h.State != model.HostDraining || h.StateReason != "person" {
			t.Fatalf("foreign drain undone: %s %q", h.State, h.StateReason)
		}
		if mw := m.window(v.ID); mw.ReleasedAt == nil || !strings.Contains(mw.ReleaseNote, "already draining for another reason") {
			t.Fatalf("note: %+v", mw)
		}
	})
	t.Run("re-drained by a person", func(t *testing.T) {
		m := newMRig(t)
		v := m.book(wbody(time.Hour, 2*time.Hour, nil), 201)
		m.at(55 * time.Minute)
		if h := m.host(); h.State != model.HostDraining {
			t.Fatalf("not drained: %s", h.State)
		}
		if w := m.do("POST", "/v1/hosts/node-2/undrain", addrNode1, nil); w.Code != 200 {
			t.Fatalf("undrain: %d %s", w.Code, w.Body.String())
		}
		if w := m.do("POST", "/v1/hosts/node-2/drain", addrNode1, map[string]any{"reason": "person"}); w.Code != 200 {
			t.Fatalf("drain: %d", w.Code)
		}
		m.at(2 * time.Hour)
		if h := m.host(); h.State != model.HostDraining || h.StateReason != "person" {
			t.Fatalf("person's drain undone: %s %q", h.State, h.StateReason)
		}
		if mw := m.window(v.ID); !strings.Contains(mw.ReleaseNote, "not this window's drain, left as is") {
			t.Fatalf("note: %+v", mw)
		}
	})
	t.Run("cancel after drain", func(t *testing.T) {
		m := newMRig(t)
		v := m.book(wbody(time.Hour, 2*time.Hour, func(b map[string]any) { b["notify"] = false }), 201)
		m.at(55 * time.Minute)
		if h := m.host(); h.State != model.HostDraining || !h.QuietDrain {
			t.Fatalf("quiet drain: %+v", h)
		}
		if w := m.do("DELETE", "/v1/maintenance/"+v.ID, addrNode1, nil); w.Code != 200 {
			t.Fatalf("cancel: %d", w.Code)
		}
		m.at(70 * time.Minute)
		if h := m.host(); h.State != model.HostActive || h.StateReason != "maintenance "+v.ID+" cancelled" {
			t.Fatalf("after cancel: %s %q", h.State, h.StateReason)
		}
	})
	t.Run("offline at drain time", func(t *testing.T) {
		m := newMRig(t)
		v := m.book(wbody(time.Hour, 2*time.Hour, nil), 201)
		m.clock = t0.Add(55 * time.Minute)
		if err := m.st.SetHostState(context.Background(), "node-2", model.HostOffline, "test", m.clock); err != nil {
			t.Fatal(err)
		}
		m.logs = nil
		m.srv.MaintenanceTick(context.Background())
		m.srv.MaintenanceTick(context.Background())
		n := 0
		for _, l := range m.logs {
			if strings.Contains(l, "maintenance "+v.ID) && strings.Contains(l, "is offline") {
				n++
			}
		}
		if n != 1 || m.window(v.ID).DrainedAt != nil {
			t.Fatalf("offline: logged %d times, window %+v (logs %v)", n, m.window(v.ID), m.logs)
		}
		if err := m.st.SetHostState(context.Background(), "node-2", model.HostActive, "back", m.clock); err != nil {
			t.Fatal(err)
		}
		m.at(80 * time.Minute)
		if h := m.host(); h.State != model.HostDraining {
			t.Fatalf("back active inside the lead: %s", h.State)
		}
	})
}
