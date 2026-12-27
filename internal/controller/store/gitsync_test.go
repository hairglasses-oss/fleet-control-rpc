package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func applyGS(t *testing.T, s *Store, hid string, f map[string]string, now time.Time) {
	t.Helper()
	err := s.withTx(context.Background(), func(q queryer) error { return applyGitSync(context.Background(), q, hid, f, now) })
	if err != nil {
		t.Fatal(err)
	}
}

// TestGitSyncThroughApplyHostReport: the facts a heartbeat carries reach the
// table through the real report path (the wiring line in hosts.go), and a later
// report without them clears the row.
func TestGitSyncThroughApplyHostReport(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-2")
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	rep := report("node-2", model.TagAgentHost, 1, now)
	rep.Report.Facts = map[string]string{"gitsync.state": "observed", "gitsync.count": "1", "gitsync.checkout.0": "name=a state=ok"}
	if err := s.ApplyHostReport(ctx, rep, now); err != nil {
		t.Fatal(err)
	}
	if f, at, found, err := s.GitSyncFacts(ctx, "node-2"); err != nil || !found || f["gitsync.checkout.0"] != "name=a state=ok" || !at.Equal(now) {
		t.Fatalf("not stored through ApplyHostReport: %v %v %v %v", f, at, found, err)
	}
	rep2 := report("node-2", model.TagAgentHost, 1, now.Add(time.Minute))
	rep2.Report.Facts = map[string]string{"compositor": "niri"}
	if err := s.ApplyHostReport(ctx, rep2, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, found, _ := s.GitSyncFacts(ctx, "node-2"); found {
		t.Fatal("a report without gitsync.* left the old reading")
	}
}

func TestGitSyncOfFiltersToTheVocabulary(t *testing.T) {
	if gitSyncOf(map[string]string{"gitsync.count": "1"}) != nil {
		t.Fatal("a report without gitsync.state must give nil")
	}
	long := strings.Repeat("x", gitSyncFactMaxLen+1)
	got := gitSyncOf(map[string]string{
		"gitsync.state": "observed", "gitsync.count": "1", "gitsync.checkout.0": "name=a", "gitsync.checkout.9": "name=j",
		"gitsync.checkout.10": "name=k", "gitsync.other": "x", "hotproc.state": "observed",
		"gitsync.reason": long, "gitsync.agent_build": "a\x00b", "gitsync.observed_at": "2026-11-13T12:00:00Z",
	})
	want := []string{"gitsync.state", "gitsync.count", "gitsync.checkout.0", "gitsync.checkout.9", "gitsync.observed_at"}
	if len(got) != len(want) {
		t.Fatalf("kept %v, want exactly %v", got, want)
	}
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("lost %s", k)
		}
	}
}

func TestGitSyncStoreRoundTripReplacedAndCleared(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	ensure(t, s, "node-2")
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

	// Before the first report the table does not exist: that reads as never
	// reported, not as an error that would 500 every host row.
	if _, _, found, err := s.GitSyncFacts(ctx, "node-2"); err != nil || found {
		t.Fatalf("never reported: found=%v err=%v", found, err)
	}
	applyGS(t, s, "node-2", map[string]string{"gitsync.state": "observed", "gitsync.count": "1", "gitsync.checkout.0": "name=a state=ok"}, now)
	f, at, found, err := s.GitSyncFacts(ctx, "node-2")
	if err != nil || !found || f["gitsync.checkout.0"] != "name=a state=ok" || !at.Equal(now) {
		t.Fatalf("facts %v at %v found %v err %v", f, at, found, err)
	}
	// Replaced, not merged: the second report has no checkout.0.
	applyGS(t, s, "node-2", map[string]string{"gitsync.state": "error", "gitsync.reason": "no_checkouts"}, now.Add(time.Minute))
	f, at, _, _ = s.GitSyncFacts(ctx, "node-2")
	if f["gitsync.state"] != "error" || len(f) != 2 || !at.Equal(now.Add(time.Minute)) {
		t.Fatalf("not replaced: %v at %v", f, at)
	}
	// A report with no gitsync.state clears the group: absent, not an old reading.
	applyGS(t, s, "node-2", map[string]string{"compositor": "niri"}, now.Add(2*time.Minute))
	if _, _, found, _ := s.GitSyncFacts(ctx, "node-2"); found {
		t.Fatal("stored group survived a report with no gitsync.state")
	}
}
