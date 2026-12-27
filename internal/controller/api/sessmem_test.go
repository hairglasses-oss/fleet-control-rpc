package api

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type smStore struct {
	*fakeStore
	rows  []model.SessMemSample
	since time.Time
}

func (s *smStore) SessMemSamples(_ context.Context, since time.Time) ([]model.SessMemSample, error) {
	s.since = since
	return s.rows, nil
}

func TestSessionMemoryRoute(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	now := r.srv.now().UTC()
	t1, t2 := now.Add(-10*time.Minute), now.Add(-5*time.Minute)
	ms := &smStore{fakeStore: r.store, rows: []model.SessMemSample{
		{Hid: "node-1", At: t1, Tool: "claude", N: 3, MiB: []int{700, 500, 300}, Basis: "pss"},
		{Hid: "node-1", At: t1, Tool: "codex", N: 1, MiB: []int{1400}, Basis: "pss"},
		{Hid: "node-2", At: t1, Tool: "claude", N: 2, MiB: []int{600, 400}, Basis: "pss"},
		{Hid: "node-1", At: t2, Tool: "claude", N: 1, MiB: []int{800}, Basis: "pss"},
		{Hid: "node-2", At: t2, Tool: "", N: 0, MiB: []int{}, Basis: "pss"},
	}}
	r.srv.Store = ms
	doc := getDoc(t, r, "/v1/sessions/memory", addrMobile, 200)
	if doc["schema"] != SchemaSessionMemory || doc["basis_mixed"] != false || !ms.since.Equal(now.Add(-7*24*time.Hour)) {
		t.Fatalf("doc = %v since=%v", doc, ms.since)
	}
	all := doc["all"].(map[string]any)
	// values: 300, 400, 500, 600, 700, 800, 1400 -> p50 600, p95 1400, max 1400
	if all["observations"] != float64(7) || all["samples"] != float64(4) || all["hosts"] != float64(2) ||
		all["p50_mib"] != float64(600) || all["p95_mib"] != float64(1400) || all["max_mib"] != float64(1400) {
		t.Errorf("all = %v", all)
	}
	tools := doc["tools"].([]any)
	if len(tools) != 2 || tools[0].(map[string]any)["tool"] != "claude" || tools[0].(map[string]any)["observations"] != float64(6) {
		t.Errorf("tools = %v", tools)
	}
	hosts := doc["hosts"].([]any)
	h1, h2 := hosts[0].(map[string]any), hosts[1].(map[string]any)
	if h1["hid"] != "node-1" || h1["sessions"].(map[string]any)["claude"] != float64(1) || h1["sessions"].(map[string]any)["codex"] != nil {
		t.Errorf("node-1 latest = %v", h1)
	}
	if len(h2["sessions"].(map[string]any)) != 0 {
		t.Errorf("node-2 latest found no session: %v", h2)
	}
	seat := doc["seat"].(map[string]any)
	// ceil(1400*1.5/1024) = 3 GiB; headroom 12*1024/1400 = 8.8
	if seat["current_gib"] != float64(12) || seat["suggested_gib"] != float64(3) || seat["headroom_x"] != 8.8 {
		t.Errorf("seat = %v", seat)
	}

	one := getDoc(t, r, "/v1/sessions/memory?tool=claude&hid=node-2&window=1d", addrMobile, 200)
	if a := one["all"].(map[string]any); a["observations"] != float64(2) || a["p95_mib"] != float64(600) || one["window_s"] != float64(86400) {
		t.Errorf("filtered = %v", one)
	}
	empty := getDoc(t, r, "/v1/sessions/memory?tool=agy", addrMobile, 200)
	if s := empty["seat"].(map[string]any); s["suggested_gib"] != nil || empty["all"].(map[string]any)["p95_mib"] != nil {
		t.Errorf("no data must give null figures: %v", empty)
	}
	for _, q := range []string{"?window=15d", "?window=-1h", "?tool=gemini", "?x=1"} {
		getDoc(t, r, "/v1/sessions/memory"+q, addrMobile, 400)
	}
	ms.rows = append(ms.rows, model.SessMemSample{Hid: "node-3", At: t2, Tool: "claude", N: 1, MiB: []int{5}, Basis: "rss"})
	if d := getDoc(t, r, "/v1/sessions/memory", addrMobile, 200); d["basis_mixed"] != true {
		t.Errorf("basis_mixed not set")
	}
}

func TestSessionMemoryNoReader(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	getDoc(t, r, "/v1/sessions/memory", addrMobile, 501)
	// /v1/sessions itself is unaffected by the new subpath.
	getDoc(t, r, "/v1/sessions", addrMobile, 200)
}

func TestNearestRank(t *testing.T) {
	v := []int{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	if *nearestRank(v, 0.5) != 50 || *nearestRank(v, 0.95) != 100 || *nearestRank(v, 0.9) != 90 || *nearestRank([]int{7}, 0.99) != 7 {
		t.Fatalf("p50=%d p90=%d p95=%d", *nearestRank(v, 0.5), *nearestRank(v, 0.9), *nearestRank(v, 0.95))
	}
}
