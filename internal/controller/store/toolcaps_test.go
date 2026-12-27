package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/place"
)

// TestToolCapsThroughApplyHostReport: tool.* facts reach the table through the
// real report path, and a later report without them clears the row.
func TestToolCapsThroughApplyHostReport(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-2")
	now := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	rep := report("node-2", model.TagAgentHost, 1, now)
	rep.Report.Facts = map[string]string{
		"tool.claude.present": "yes", "tool.claude.version": "2.1.323",
		"tool.cline.present": "no", "compositor": "niri",
	}
	if err := s.ApplyHostReport(ctx, rep, now); err != nil {
		t.Fatal(err)
	}
	f, at, found, err := s.ToolCapsFacts(ctx, "node-2")
	if err != nil || !found || f["tool.claude.version"] != "2.1.323" || !at.Equal(now) {
		t.Fatalf("not stored through ApplyHostReport: %v %v %v %v", f, at, found, err)
	}
	if _, ok := f["compositor"]; ok {
		t.Fatalf("a non-tool fact was stored: %v", f)
	}
	rep2 := report("node-2", model.TagAgentHost, 1, now.Add(time.Minute))
	rep2.Report.Facts = map[string]string{"compositor": "niri"}
	if err := s.ApplyHostReport(ctx, rep2, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, found, _ := s.ToolCapsFacts(ctx, "node-2"); found {
		t.Fatal("a report without tool.* left the old reading")
	}
}

func TestToolCapsOfFiltersToTheVocabulary(t *testing.T) {
	if toolCapsOf(map[string]string{"tool.claude.version": "1.0"}) != nil {
		t.Fatal("a report without any tool.<name>.present must give nil")
	}
	got := toolCapsOf(map[string]string{
		"tool.codex.present":    "yes",
		"tool.gemini.present":   "yes",                   // unknown tool
		"tool.codex.argv":       "x",                     // unknown field
		"tool.codex.version":    strings.Repeat("9", 65), // over the bound
		"tool.codex.headless":   "y\x00es",               // NUL
		"tool.codex.checked_at": "2026-11-13T16:00:00Z",
	})
	if len(got) != 2 || got["tool.codex.present"] != "yes" || got["tool.codex.checked_at"] == "" {
		t.Fatalf("toolCapsOf = %v", got)
	}
}

func TestToolCapsKeepsAgyCanaryOnly(t *testing.T) {
	got := toolCapsOf(map[string]string{
		"tool.agy.present": "yes", "tool.agy.canary": "fail", "tool.agy.canary_reason": "auth",
		"tool.agy.canary_at": "2026-11-13T16:00:00Z", "tool.agy.models": "3", "tool.agy.default_model": "yes",
		"tool.claude.present": "yes", "tool.claude.canary": "ok", // canary keys exist for agy only
	})
	for _, k := range []string{"tool.agy.canary", "tool.agy.canary_reason", "tool.agy.canary_at", "tool.agy.models", "tool.agy.default_model"} {
		if _, ok := got[k]; !ok {
			t.Errorf("%s dropped", k)
		}
	}
	if _, ok := got["tool.claude.canary"]; ok {
		t.Errorf("tool.claude.canary kept")
	}
}

// TestToolCapsKeepsCodexCanary: the four codex canary keys are in the
// vocabulary; keys outside it (a codex model count, a reset on another tool)
// and values over the 64-byte bound are still dropped.
func TestToolCapsKeepsCodexCanary(t *testing.T) {
	got := toolCapsOf(map[string]string{
		"tool.codex.present": "yes", "tool.codex.canary": "fail", "tool.codex.canary_reason": "quota",
		"tool.codex.canary_at": "2026-11-14T20:00:00Z", "tool.codex.canary_resets_at": "2026-11-14T23:00:00Z",
		"tool.codex.models":             "3", // agy only
		"tool.codex.canary_account":     "x", // unknown field
		"tool.agy.present":              "yes",
		"tool.agy.canary_resets_at":     "2026-11-14T23:00:00Z", // codex only
		"tool.claude.present":           "yes",
		"tool.claude.canary_resets_at":  "2026-11-14T23:00:00Z",
		"tool.cline.canary":             "fail",
		"tool.codex.canary_reason_long": "x",
	})
	for _, k := range []string{"tool.codex.canary", "tool.codex.canary_reason", "tool.codex.canary_at", "tool.codex.canary_resets_at"} {
		if _, ok := got[k]; !ok {
			t.Errorf("%s dropped", k)
		}
	}
	for _, k := range []string{"tool.codex.models", "tool.codex.canary_account", "tool.agy.canary_resets_at", "tool.claude.canary_resets_at", "tool.cline.canary", "tool.codex.canary_reason_long"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s kept", k)
		}
	}
	long := toolCapsOf(map[string]string{"tool.codex.present": "yes", "tool.codex.canary_resets_at": strings.Repeat("9", 65)})
	if _, ok := long["tool.codex.canary_resets_at"]; ok {
		t.Errorf("an over-long canary_resets_at was kept")
	}
}

// TestCodexCanaryRefusesPlacementThroughStore: the facts a walled host
// reports survive ApplyHostReport, come back through ToolCapsFacts and make the
// placer refuse tool=codex there while tool=claude still places.
func TestCodexCanaryRefusesPlacementThroughStore(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-4")
	now := time.Date(2026, 11, 14, 20, 0, 0, 0, time.UTC)
	rep := report("node-4", model.TagAgentHost, 1, now)
	rep.Report.Facts = map[string]string{
		"tool.claude.present": "yes", "tool.claude.headless": "yes",
		"tool.codex.present": "yes", "tool.codex.headless": "yes",
		"tool.codex.canary": "fail", "tool.codex.canary_reason": "quota",
		"tool.codex.canary_at": "2026-11-14T20:00:00Z", "tool.codex.canary_resets_at": "2026-11-14T23:00:00Z",
	}
	if err := s.ApplyHostReport(ctx, rep, now); err != nil {
		t.Fatal(err)
	}
	f, at, found, err := s.ToolCapsFacts(ctx, "node-4")
	if err != nil || !found {
		t.Fatalf("ToolCapsFacts: %v %v", found, err)
	}
	ptr := func(t time.Time) *time.Time { return &t }
	snap := model.HostSnapshot{
		Host: model.Host{
			Hid: "node-4", Tag: model.TagAgentHost, State: model.HostActive,
			VerifiedAt: ptr(now.Add(-time.Hour)), LastHeartbeat: ptr(now.Add(-5 * time.Second)),
		},
		Labels: map[string]model.Label{},
		Load1:  1, NProc: 16, SeatsTotal: 4, SeatsFree: 2,
		Tools: model.ParseToolCaps(f, at),
	}
	rc := place.Receipt{Host: "node-4", Verdict: "PASS", OK: true, VerifiedAt: now.Add(-time.Hour)}
	req := func(tool string, cmd ...string) model.Request {
		return model.Request{Schema: model.SchemaRun, Kind: "agent", Tool: tool, Cmd: cmd, Holder: "h"}
	}
	c := place.Eligible(snap, req("codex", "codex"), now, rc)
	if c.Eligible || c.Cause != "tool" || !strings.Contains(strings.Join(c.Reasons, "; "), "tool codex canary failed (quota)") {
		t.Fatalf("codex on a walled host: eligible=%v cause=%q reasons=%v", c.Eligible, c.Cause, c.Reasons)
	}
	if c := place.Eligible(snap, req("claude", "claude"), now, rc); c.Cause == "tool" {
		t.Fatalf("claude refused on the walled-codex host: %v", c.Reasons)
	}
}
