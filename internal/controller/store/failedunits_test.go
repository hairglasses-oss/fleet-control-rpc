package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func failedFacts(at time.Time, scope string, count int, rows ...string) map[string]string {
	f := map[string]string{
		"units.failed.checked_at":          at.UTC().Format(time.RFC3339),
		"units.failed." + scope + ".state": "ok",
		"units.failed." + scope + ".count": fmt.Sprint(count),
	}
	for i, r := range rows {
		f[fmt.Sprintf("units.failed.%s.%02d", scope, i)] = r
	}
	return f
}

func applyFailed(t *testing.T, s *Store, hid string, at time.Time, facts map[string]string) {
	t.Helper()
	rep := report(hid, model.TagAgentHost, 1, at)
	rep.Report.Facts = facts
	if err := s.ApplyHostReport(context.Background(), rep, at); err != nil {
		t.Fatal(err)
	}
}

func episodes(t *testing.T, s *Store) []model.FailedUnitEpisode {
	t.Helper()
	eps, err := s.FailedUnitEpisodes(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return eps
}

func TestFailedUnitsThroughApplyHostReport(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-2")
	t0 := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	since := t0.Add(-30 * time.Minute)

	applyFailed(t, s, "node-2", t0, failedFacts(t0, "user", 2,
		"a.service "+since.Format(time.RFC3339), "b.service -"))
	eps := episodes(t, s)
	if len(eps) != 2 {
		t.Fatalf("episodes = %+v", eps)
	}
	if e := eps[0]; e.Unit != "a.service" || !e.FirstSeen.Equal(since) || e.FirstSeenSource != "systemd" || e.RecoveredAt != nil {
		t.Errorf("a = %+v", e)
	}
	if e := eps[1]; e.Unit != "b.service" || !e.FirstSeen.Equal(t0) || e.FirstSeenSource != "controller" {
		t.Errorf("b = %+v", e)
	}

	// Next report: a still failed (first_seen kept even if systemd's changed), b gone.
	t1 := t0.Add(time.Minute)
	applyFailed(t, s, "node-2", t1, failedFacts(t1, "user", 1, "a.service "+t1.Format(time.RFC3339)))
	eps = episodes(t, s)
	if len(eps) != 2 {
		t.Fatalf("episodes = %+v", eps)
	}
	if e := eps[0]; !e.FirstSeen.Equal(since) || !e.LastSeen.Equal(t1) || e.RecoveredAt != nil {
		t.Errorf("a after second report = %+v", e)
	}
	if e := eps[1]; e.RecoveredAt == nil || !e.RecoveredAt.Equal(t1) {
		t.Errorf("b not recovered at t1: %+v", e)
	}

	// b fails again: a new episode, the closed one stays.
	t2 := t1.Add(time.Minute)
	applyFailed(t, s, "node-2", t2, failedFacts(t2, "user", 2, "a.service -", "b.service -"))
	if eps = episodes(t, s); len(eps) != 3 {
		t.Fatalf("a re-failure did not open a new episode: %+v", eps)
	}
}

func TestFailedUnitsNeverRecoverFromSilence(t *testing.T) {
	t0 := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	cases := map[string]map[string]string{
		"no facts":      {"compositor": "niri"},
		"scope unknown": {"units.failed.checked_at": t1.Format(time.RFC3339), "units.failed.user.state": "unknown", "units.failed.user.count": "0"},
		"other scope":   failedFacts(t1, "system", 0),
		"truncated":     failedFacts(t1, "user", 40, "c.service -"),
		"bad row":       failedFacts(t1, "user", 1, "not a unit"),
		"bad count":     {"units.failed.user.state": "ok", "units.failed.user.count": "x"},
	}
	for name, facts := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			ensure(t, s, "node-2")
			applyFailed(t, s, "node-2", t0, failedFacts(t0, "user", 1, "a.service -"))
			applyFailed(t, s, "node-2", t1, facts)
			for _, e := range episodes(t, s) {
				if e.Unit == "a.service" && e.RecoveredAt != nil {
					t.Fatalf("closed by %s: %+v", name, e)
				}
			}
		})
	}
}

func TestFailedUnitsObservationTime(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-2")
	t0 := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	applyFailed(t, s, "node-2", t0, failedFacts(t0, "user", 1, "a.service -"))
	// The agent observed recovery at t0+2m but the report lands at t0+10m.
	obs := t0.Add(2 * time.Minute)
	f := failedFacts(obs, "user", 0)
	rep := report("node-2", model.TagAgentHost, 1, t0.Add(10*time.Minute))
	rep.Report.Facts = f
	if err := s.ApplyHostReport(context.Background(), rep, t0.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	eps := episodes(t, s)
	if len(eps) != 1 || eps[0].RecoveredAt == nil || !eps[0].RecoveredAt.Equal(obs) {
		t.Fatalf("recovered_at should be the observation time: %+v", eps)
	}
	// A checked_at in the future is ignored (controller clock used).
	ensure(t, s, "node-3")
	applyFailed(t, s, "node-3", t0, failedFacts(t0.Add(time.Hour), "user", 1, "x.service "+t0.Add(2*time.Hour).Format(time.RFC3339)))
	for _, e := range episodes(t, s) {
		if e.Hid == "node-3" && (!e.FirstSeen.Equal(t0) || e.FirstSeenSource != "controller") {
			t.Fatalf("future times trusted: %+v", e)
		}
	}
}

func TestFailedUnitsRetentionAndWindow(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-2")
	t0 := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	applyFailed(t, s, "node-2", t0, failedFacts(t0, "user", 1, "old.service -"))
	applyFailed(t, s, "node-2", t0.Add(time.Hour), failedFacts(t0.Add(time.Hour), "user", 0))
	later := t0.Add(failedUnitsRetention + 2*time.Hour)
	eps, err := s.FailedUnitEpisodes(context.Background(), later.Add(-time.Hour))
	if err != nil || len(eps) != 0 {
		t.Fatalf("window should exclude the old closed episode: %+v %v", eps, err)
	}
	applyFailed(t, s, "node-2", later, map[string]string{"compositor": "niri"})
	if eps := episodes(t, s); len(eps) != 0 {
		t.Fatalf("closed episode past retention not pruned: %+v", eps)
	}
}

func TestFailedUnitEpisodesWithoutTable(t *testing.T) {
	s := newStore(t)
	eps, err := s.FailedUnitEpisodes(context.Background(), time.Time{})
	if err != nil || eps != nil {
		t.Fatalf("got %v %v", eps, err)
	}
}
