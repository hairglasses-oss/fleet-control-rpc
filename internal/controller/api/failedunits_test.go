package api

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type fuStore struct {
	*fakeStore
	eps   []model.FailedUnitEpisode
	since time.Time
}

func (s *fuStore) FailedUnitEpisodes(_ context.Context, since time.Time) ([]model.FailedUnitEpisode, error) {
	s.since = since
	return s.eps, nil
}

func TestFailedUnitsRoute(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	now := r.srv.now().UTC()
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	fs := &fuStore{fakeStore: r.store, eps: []model.FailedUnitEpisode{
		{Hid: "node-2", Scope: "user", Unit: "a.service", FirstSeen: now.Add(-2 * time.Hour), FirstSeenSource: "systemd", LastSeen: now},
		{Hid: "node-1", Scope: "user", Unit: "b.service", FirstSeen: now.Add(-50 * time.Minute), FirstSeenSource: "systemd", LastSeen: now.Add(-40 * time.Minute), RecoveredAt: at(-40 * time.Minute)},
		{Hid: "node-1", Scope: "system", Unit: "c.timer", FirstSeen: now.Add(-30 * time.Minute), FirstSeenSource: "controller", LastSeen: now.Add(-10 * time.Minute), RecoveredAt: at(-0)},
	}}
	r.srv.Store = fs
	doc := getDoc(t, r, "/v1/units/failed", addrMobile, 200)
	if doc["schema"] != SchemaFailedUnits || doc["open_n"] != float64(1) || doc["recovered_n"] != float64(2) {
		t.Fatalf("doc = %v", doc)
	}
	if doc["window_s"] != float64(7*24*3600) || !fs.since.Equal(now.Add(-7*24*time.Hour)) {
		t.Errorf("default window: %v since=%v", doc["window_s"], fs.since)
	}
	m := doc["mttr"].(map[string]any)
	// durations 600 s and 1800 s: mean 1200, p50 600 (nearest rank), p90 1800, max 1800.
	if m["n"] != float64(2) || m["mean_s"] != float64(1200) || m["p50_s"] != float64(600) || m["p90_s"] != float64(1800) || m["max_s"] != float64(1800) {
		t.Errorf("mttr = %v", m)
	}
	hosts := doc["hosts"].([]any)
	if len(hosts) != 2 || hosts[0].(map[string]any)["hid"] != "node-1" {
		t.Fatalf("hosts = %v", hosts)
	}
	open := hosts[1].(map[string]any)["open"].([]any)[0].(map[string]any)
	if open["unit"] != "a.service" || open["duration_s"] != float64(7200) {
		t.Errorf("open row = %v", open)
	}
	if _, ok := open["recovered_at"]; ok {
		t.Errorf("open row carries recovered_at")
	}

	one := getDoc(t, r, "/v1/units/failed?hid=node-2&window=1d", addrMobile, 200)
	if one["window_s"] != float64(24*3600) || len(one["hosts"].([]any)) != 1 || one["recovered_n"] != float64(0) {
		t.Errorf("hid+window filter: %v", one)
	}
	if mm := one["mttr"].(map[string]any); mm["n"] != float64(0) || mm["mean_s"] != nil {
		t.Errorf("empty mttr must be null figures: %v", mm)
	}
	for _, q := range []string{"?window=0s", "?window=91d", "?window=x", "?bogus=1"} {
		getDoc(t, r, "/v1/units/failed"+q, addrMobile, 400)
	}
}

func TestFailedUnitsNoReader(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	getDoc(t, r, "/v1/units/failed", addrMobile, 501)
}

func TestMTTROfNearestRank(t *testing.T) {
	m := mttrOf([]int64{50, 10, 40, 20, 30, 60, 70, 80, 90, 100})
	if *m.P50S != 50 || *m.P90S != 90 || *m.MaxS != 100 || *m.MeanS != 55 {
		t.Fatalf("mttr = %+v", m)
	}
	if m := mttrOf([]int64{5}); *m.P50S != 5 || *m.P90S != 5 {
		t.Fatalf("single = %+v", m)
	}
}
