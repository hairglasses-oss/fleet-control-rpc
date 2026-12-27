package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func goodFacts(now time.Time) map[string]string {
	return map[string]string{
		"compositor":              "niri",
		"host_map.mtime":          now.Add(-30 * time.Second).UTC().Format(time.RFC3339),
		"claude_slot.slot":        "acct-03",
		"claude_slot.auth_method": "claude.ai",
		"claude_slot.email_sha8":  "0a1b2c3d",
		"claude_slot.forced":      "true",
		"claude_slot.source":      "auth_status",
		"claude_slot.observed_at": now.Add(-time.Minute).UTC().Format(time.RFC3339),
	}
}

func applyFacts(t *testing.T, s *Store, hid string, f map[string]string, now time.Time) {
	t.Helper()
	rep := report(hid, model.TagAgentHost, 1, now)
	rep.Report.Facts = f
	if err := s.ApplyHostReport(context.Background(), rep, now); err != nil {
		t.Fatal(err)
	}
}

func TestParseHostFactsTable(t *testing.T) {
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	mut := func(k, v string) map[string]string { f := goodFacts(now); f[k] = v; return f }
	del := func(k string) map[string]string { f := goodFacts(now); delete(f, k); return f }
	long := strings.Repeat("a", 49)
	cases := []struct {
		name         string
		facts        map[string]string
		wantComp     string
		wantMap      string // "mtime", "absent", ""
		wantSlot     bool
		wantSlotUnkn bool
	}{
		{"all good", goodFacts(now), "niri", "mtime", true, false},
		{"compositor outside vocabulary", mut("compositor", "sway"), "", "mtime", true, false},
		{"compositor uppercase", mut("compositor", "NIRI"), "", "mtime", true, false},
		{"host map absent", mut("host_map.mtime", "absent"), "niri", "absent", true, false},
		{"host map garbage", mut("host_map.mtime", "yesterday"), "niri", "", true, false},
		{"host map in the far future", mut("host_map.mtime", now.Add(time.Hour).Format(time.RFC3339)), "niri", "", true, false},
		{"slot with a space", mut("claude_slot.slot", "a b"), "niri", "mtime", false, false},
		{"slot too long", mut("claude_slot.slot", long), "niri", "mtime", false, false},
		{"method with a semicolon", mut("claude_slot.auth_method", "a;b"), "niri", "mtime", false, false},
		{"sha8 uppercase", mut("claude_slot.email_sha8", "0A1B2C3D"), "niri", "mtime", false, false},
		{"sha8 is an email", mut("claude_slot.email_sha8", "a@b.invalid"), "niri", "mtime", false, false},
		{"forced not a bool", mut("claude_slot.forced", "yes"), "niri", "mtime", false, false},
		{"source outside vocabulary", mut("claude_slot.source", "guess"), "niri", "mtime", false, false},
		{"observed_at garbage", mut("claude_slot.observed_at", "now"), "niri", "mtime", false, false},
		{"group missing a key", del("claude_slot.source"), "niri", "mtime", false, false},
		{"unknown source with a slot", mut("claude_slot.source", "unknown"), "niri", "mtime", false, false},
		{"unknown source, all empty", func() map[string]string {
			f := goodFacts(now)
			f["claude_slot.source"], f["claude_slot.slot"], f["claude_slot.auth_method"] = "unknown", "", ""
			f["claude_slot.email_sha8"], f["claude_slot.forced"] = "", "false"
			return f
		}(), "niri", "mtime", true, true},
		{"no facts at all", map[string]string{}, "", "", false, false},
		{"slot_source names the slot", mut("claude_slot.slot_source", "install_record"), "niri", "mtime", true, false},
		{"slot_source empty beside a slot", mut("claude_slot.slot_source", ""), "niri", "mtime", false, false},
		{"slot_source outside vocabulary", mut("claude_slot.slot_source", "roster"), "niri", "mtime", false, false},
		{"slot_source without a slot", func() map[string]string {
			f := goodFacts(now)
			f["claude_slot.slot"], f["claude_slot.slot_source"] = "", "config_dir"
			return f
		}(), "niri", "mtime", false, false},
		{"no slot, empty slot_source", func() map[string]string {
			f := goodFacts(now)
			f["claude_slot.slot"], f["claude_slot.slot_source"] = "", ""
			return f
		}(), "niri", "mtime", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseHostFacts(model.HostFacts{}, c.facts, now)
			if got.Compositor != c.wantComp {
				t.Errorf("compositor %q want %q", got.Compositor, c.wantComp)
			}
			switch c.wantMap {
			case "mtime":
				if got.HostMapMtime == nil || got.HostMapAbsent {
					t.Errorf("host map %+v", got)
				}
			case "absent":
				if got.HostMapMtime != nil || !got.HostMapAbsent {
					t.Errorf("host map %+v", got)
				}
			default:
				if got.HostMapMtime != nil || got.HostMapAbsent {
					t.Errorf("host map %+v", got)
				}
			}
			if (got.ClaudeSlot != nil) != c.wantSlot {
				t.Fatalf("slot %+v, want present=%v", got.ClaudeSlot, c.wantSlot)
			}
			if c.wantSlotUnkn && got.ClaudeSlot.Source != "unknown" {
				t.Errorf("slot %+v", got.ClaudeSlot)
			}
			if got.ClaudeSlot != nil && got.ClaudeSlot.SlotSource != c.facts["claude_slot.slot_source"] {
				t.Errorf("slot_source %q want %q", got.ClaudeSlot.SlotSource, c.facts["claude_slot.slot_source"])
			}
		})
	}
}

// TestHostFactsRoundTrip: facts survive a report, are readable through
// HostFacts, a later report with an invalid value keeps the stored one, and a
// valid one replaces it.
func TestHostFactsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)

	if f, err := s.HostFacts(ctx, "node-1"); err != nil || f.Compositor != "" || f.ClaudeSlot != nil {
		t.Fatalf("before any report: %+v %v", f, err)
	}
	applyFacts(t, s, "node-1", goodFacts(now), now)
	f, err := s.HostFacts(ctx, "node-1")
	if err != nil || f.Compositor != "niri" || f.ClaudeSlot == nil || f.ClaudeSlot.Slot != "acct-03" ||
		!f.ClaudeSlot.Forced || f.ClaudeSlot.EmailSHA8 != "0a1b2c3d" || f.HostMapMtime == nil ||
		!f.HostMapMtime.Equal(now.Add(-30*time.Second)) || !f.ClaudeSlot.ObservedAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("round trip: %+v %v", f, err)
	}
	// Invalid values and a report without the facts leave everything in place.
	bad := goodFacts(now)
	bad["compositor"], bad["claude_slot.slot"], bad["host_map.mtime"] = "sway", "a b", "x"
	applyFacts(t, s, "node-1", bad, now.Add(time.Minute))
	applyFacts(t, s, "node-1", map[string]string{}, now.Add(2*time.Minute))
	g, _ := s.HostFacts(ctx, "node-1")
	if g.Compositor != "niri" || g.ClaudeSlot.Slot != "acct-03" || g.HostMapMtime == nil {
		t.Fatalf("invalid report replaced the stored facts: %+v", g)
	}
	// A valid change replaces: compositor flips, the file disappears.
	nf := goodFacts(now)
	nf["compositor"], nf["host_map.mtime"] = "hyprland", "absent"
	applyFacts(t, s, "node-1", nf, now.Add(3*time.Minute))
	h, _ := s.HostFacts(ctx, "node-1")
	if h.Compositor != "hyprland" || !h.HostMapAbsent || h.HostMapMtime != nil {
		t.Fatalf("valid change not applied: %+v", h)
	}
	// Another host is untouched.
	ensure(t, s, "node-2")
	if o, _ := s.HostFacts(ctx, "node-2"); o.Compositor != "" {
		t.Fatalf("node-2 picked up node-1's facts: %+v", o)
	}
}

// TestHostFactsNoEmail: nothing stored for the slot can carry an email.
func TestHostFactsNoEmail(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	f := goodFacts(now)
	f["claude_slot.email_sha8"] = "someone@" + "example.invalid" // a probe bug: the hash field carries an email
	applyFacts(t, s, "node-1", f, now)
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT facts_json FROM fleet_host_facts WHERE hid='node-1'`).Scan(&raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "example.invalid") || strings.Contains(raw, "@") {
		t.Fatalf("email reached the store: %s", raw)
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil || m["claude_slot"] != nil {
		t.Fatalf("slot group with a bad hash was accepted: %s", raw)
	}
}

// TestProbeFactsAcceptedByController: the facts the real probe collector
// emits pass the controller's vocabulary checks, so the two cannot drift.
func TestProbeFactsAcceptedByController(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "proc", "7"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "proc", "7", "comm"), []byte("niri\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	rep := probe.Collect(context.Background(), probe.FixtureSource{Dir: dir}, probe.Options{
		Hostname: "node-1", Now: func() time.Time { return now },
		Getenv: func(k string) string {
			if k == "HOME" {
				return "/home/probe-vs-controller"
			}
			return ""
		},
	})
	got := parseHostFacts(model.HostFacts{}, rep.Facts, now)
	if got.Compositor != "niri" || !got.HostMapAbsent || got.ClaudeSlot == nil || got.ClaudeSlot.Source != "unknown" {
		t.Fatalf("controller rejected the probe's facts: %+v from %v", got, rep.Facts)
	}
}

// TestProbeInstallRecordSlotAccepted: the probe's install-record slot, with its
// slot_source, passes the controller and keeps its provenance; the record's
// fingerprint never reaches the facts.
func TestProbeInstallRecordSlotAccepted(t *testing.T) {
	dir := t.TempDir()
	home := "/home/probe-install-record"
	rec := filepath.Join(dir, home, ".config", "claude", "oauth-token.install-record")
	if err := os.MkdirAll(filepath.Dir(rec), 0o700); err != nil {
		t.Fatal(err)
	}
	fp := "f00dfeedf00dfeed"
	body := `{"slot": "acct-03", "sha16": "` + fp + `", "installed_at": 1762790000, "backup": null, "preexisting": false}`
	if err := os.WriteFile(rec, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	rep := probe.Collect(context.Background(), probe.FixtureSource{Dir: dir}, probe.Options{
		Hostname: "node-1", Now: func() time.Time { return now },
		Getenv: func(k string) string {
			if k == "HOME" {
				return home
			}
			return ""
		},
	})
	for k, v := range rep.Facts {
		if strings.Contains(v, fp) {
			t.Fatalf("fact %s carries the record fingerprint", k)
		}
	}
	got := parseHostFacts(model.HostFacts{}, rep.Facts, now)
	cs := got.ClaudeSlot
	if cs == nil || cs.Slot != "acct-03" || cs.SlotSource != model.SlotSrcInstallRecord || cs.Source != model.ClaudeSrcInstallRecord {
		t.Fatalf("controller view %+v from %v", cs, rep.Facts)
	}
}

func TestProbeComputeUnitAcceptedByControllerAndValidated(t *testing.T) {
	dir := t.TempDir()
	uid := 1000
	if err := os.MkdirAll(filepath.Join(dir, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dev", "kvm"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	cgDir := filepath.Join(dir, "sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service")
	if err := os.MkdirAll(cgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "cgroup.subtree_control"), []byte("cpu io memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmd", "systemctl.__no_pager.out"), []byte("LoadState=loaded\nActiveState=active\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 17, 21, 0, 0, 0, time.UTC)
	rep := probe.Collect(context.Background(), probe.FixtureSource{Dir: dir}, probe.Options{
		Hostname: "node-3",
		UID:      &uid,
		Now:      func() time.Time { return now },
	})
	got := parseHostFacts(model.HostFacts{}, rep.Facts, now)
	if got.ComputeUnit == nil {
		t.Fatalf("expected ComputeUnit in HostFacts, got nil from %v", rep.Facts)
	}
	cu := got.ComputeUnit
	if cu.Schema != model.ComputeUnitSchema || cu.ComputeUnitTier != model.ComputeUnitTierKVMFirecracker {
		t.Fatalf("unexpected compute unit schema/tier: %+v", cu)
	}
	if cu.KVMAvailable == nil || !*cu.KVMAvailable || cu.CgroupIODelegated == nil || !*cu.CgroupIODelegated || cu.ADOTCollectorActive == nil || !*cu.ADOTCollectorActive {
		t.Fatalf("unexpected compute unit booleans: %+v", cu)
	}

	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-3")
	applyFacts(t, s, "node-3", rep.Facts, now)
	stored, err := s.HostFacts(ctx, "node-3")
	if err != nil || stored.ComputeUnit == nil || stored.ComputeUnit.ComputeUnitTier != model.ComputeUnitTierKVMFirecracker {
		t.Fatalf("stored compute unit mismatch: %+v %v", stored.ComputeUnit, err)
	}

	badSchema := map[string]string{
		"compute_unit.schema": "fleet.compute-unit.v999",
		"kvm_available":       "true",
		"compute_unit_tier":   model.ComputeUnitTierKVMFirecracker,
	}
	if bad := parseHostFacts(model.HostFacts{}, badSchema, now); bad.ComputeUnit != nil {
		t.Fatalf("expected invalid schema to reject ComputeUnit, got %+v", bad.ComputeUnit)
	}

	contradictory := map[string]string{
		"kvm_available":     "false",
		"compute_unit_tier": model.ComputeUnitTierKVMFirecracker,
	}
	if bad := parseHostFacts(model.HostFacts{}, contradictory, now); bad.ComputeUnit != nil {
		t.Fatalf("expected contradictory kvm_available/tier to reject ComputeUnit, got %+v", bad.ComputeUnit)
	}

	garbage := map[string]string{
		"kvm_available":         "yes",
		"cgroup_io_delegated":   "1",
		"compute_unit_tier":     "docker-root",
		"adot_collector_active": "running",
	}
	if bad := parseHostFacts(model.HostFacts{}, garbage, now); bad.ComputeUnit != nil {
		t.Fatalf("expected invalid vocabulary values to reject ComputeUnit, got %+v", bad.ComputeUnit)
	}
}
