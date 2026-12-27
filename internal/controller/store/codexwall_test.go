package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestCodexWallOfFiltersToTheVocabulary(t *testing.T) {
	if codexWallOf(map[string]string{"codexwall.scanned": "1"}) != nil {
		t.Fatal("a report without codexwall.state must give nil")
	}
	long := strings.Repeat("x", codexWallFactMaxLen+1)
	got := codexWallOf(map[string]string{
		"codexwall.state": "observed", "codexwall.counts": "stopped_at_wall=0", "codexwall.t.0": "thread=a", "codexwall.t.39": "thread=z",
		"codexwall.t.40": "thread=over", "codexwall.t.x": "bad", "codexwall.other": "x", "gitsync.state": "observed",
		"codexwall.reason": long, "codexwall.agent_build": "a\x00b", "codexwall.observed_at": "2026-11-13T12:00:00Z",
	})
	want := []string{"codexwall.state", "codexwall.counts", "codexwall.t.0", "codexwall.t.39", "codexwall.observed_at"}
	if len(got) != len(want) {
		t.Fatalf("kept %v, want exactly %v", got, want)
	}
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("lost %s", k)
		}
	}
}

func TestCodexWallStoreRoundTripReplacedAndCleared(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	ensure(t, s, "node-2")
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	if _, _, found, err := s.CodexWallFacts(ctx, "node-2"); err != nil || found {
		t.Fatalf("never reported: found=%v err=%v", found, err)
	}
	if err := s.ApplyCodexWall(ctx, "node-2", map[string]string{"codexwall.state": "observed", "codexwall.t.0": "thread=a"}, now); err != nil {
		t.Fatal(err)
	}
	f, at, found, err := s.CodexWallFacts(ctx, "node-2")
	if err != nil || !found || f["codexwall.t.0"] != "thread=a" || !at.Equal(now) {
		t.Fatalf("facts %v at %v found %v err %v", f, at, found, err)
	}
	if err := s.ApplyCodexWall(ctx, "node-2", map[string]string{"codexwall.state": "error", "codexwall.reason": "timeout"}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f, at, _, _ = s.CodexWallFacts(ctx, "node-2")
	if f["codexwall.state"] != "error" || len(f) != 2 || !at.Equal(now.Add(time.Minute)) {
		t.Fatalf("not replaced: %v at %v", f, at)
	}
	if err := s.ApplyCodexWall(ctx, "node-2", map[string]string{"compositor": "niri"}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, found, _ := s.CodexWallFacts(ctx, "node-2"); found {
		t.Fatal("stored group survived a report with no codexwall.state")
	}
}

// TestCodexWallThroughApplyHostReport: the facts reach the table inside the
// report transaction (the wiring line in hosts.go), like gitsync, and a later
// report without them clears the row.
func TestCodexWallThroughApplyHostReport(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-2")
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	rep := report("node-2", model.TagAgentHost, 1, now)
	rep.Report.Facts = map[string]string{"codexwall.state": "observed", "codexwall.counts": "stopped_at_wall=0 walled_open=0 wall_passed=0"}
	if err := s.ApplyHostReport(ctx, rep, now); err != nil {
		t.Fatal(err)
	}
	if f, at, found, err := s.CodexWallFacts(ctx, "node-2"); err != nil || !found || f["codexwall.state"] != "observed" || !at.Equal(now) {
		t.Fatalf("not stored through ApplyHostReport: %v %v %v %v", f, at, found, err)
	}
	rep2 := report("node-2", model.TagAgentHost, 1, now.Add(time.Minute))
	rep2.Report.Facts = map[string]string{"compositor": "niri"}
	if err := s.ApplyHostReport(ctx, rep2, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, found, _ := s.CodexWallFacts(ctx, "node-2"); found {
		t.Fatal("a report without codexwall.* left the old reading")
	}
}
