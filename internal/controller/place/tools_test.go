package place

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func toolReq(kind, tool, prompt string, cmd ...string) model.Request {
	return model.Request{Schema: model.SchemaRun, Kind: kind, Tool: tool, Prompt: prompt, Cmd: cmd, Holder: "h"}
}

func TestExpandTool(t *testing.T) {
	codexHeadless := []string{"codex", "exec", "-m", "gpt-6-astra", "-c", "model_reasoning_effort=high", "fix the test"}
	cases := []struct {
		name    string
		req     model.Request
		wantCmd []string
		wantErr string
	}{
		{"no tool, cmd kept", toolReq("agent", "", "", "make", "ci"), []string{"make", "ci"}, ""},
		{"prompt without tool", toolReq("agent", "", "hi"), nil, "prompt needs a tool"},
		{"unknown tool", toolReq("agent", "gemini", ""), nil, "unknown tool"},
		{"cmd names another binary", toolReq("agent", "claude", "", "/usr/bin/codex"), nil, "cmd[0] is \"codex\" but tool is claude"},
		{"cmd matches tool", toolReq("agent", "claude", "", "/home/user/.local/bin/claude", "--resume"), []string{"/home/user/.local/bin/claude", "--resume"}, ""},
		{"cmd and prompt", toolReq("agent", "claude", "x", "claude"), nil, "exclusive"},
		{"claude interactive", toolReq("agent", "claude", ""), []string{"claude"}, ""},
		{"codex interactive", toolReq("agent", "codex", ""), []string{"codex", "-m", "gpt-6-astra", "-c", "model_reasoning_effort=high"}, ""},
		{"agy interactive", toolReq("agent", "agy", ""), []string{"agy", "--model", "gemini-4-carbon-high"}, ""},
		{"claude headless", toolReq("agent", "claude", "fix the test"), []string{"claude", "-p", "fix the test"}, ""},
		{"codex headless job", toolReq("job", "codex", "fix the test"), codexHeadless, ""},
		{"agy headless", toolReq("agent", "agy", "fix the test"), []string{"agy", "--model", "gemini-4-carbon-high", "-p", "fix the test"}, ""},
		{"cline headless", toolReq("agent", "cline", "fix the test"), []string{"cline", "-y", "fix the test"}, ""},
		{"job without prompt", toolReq("job", "claude", ""), nil, "a job by tool needs a prompt"},
		{"prompt looks like a flag", toolReq("agent", "claude", "--dangerously"), nil, "must not start with '-'"},
		{"prompt too long", toolReq("agent", "claude", strings.Repeat("a", MaxToolPromptLen+1)), nil, "longer than"},
		{"prompt with NUL", toolReq("agent", "claude", "a\x00b"), nil, "NUL"},
	}
	for _, tc := range cases {
		got, err := ExpandTool(tc.req)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected err %v", tc.name, err)
			continue
		}
		if !reflect.DeepEqual(got.Cmd, tc.wantCmd) {
			t.Errorf("%s: cmd = %q, want %q", tc.name, got.Cmd, tc.wantCmd)
		}
	}
	// The profile table covers exactly the tool vocabulary.
	if len(ToolProfiles) != len(model.ToolNames) {
		t.Fatalf("ToolProfiles has %d rows, ToolNames %d", len(ToolProfiles), len(model.ToolNames))
	}
	for _, n := range model.ToolNames {
		if _, ok := ToolProfiles[n]; !ok {
			t.Errorf("no profile for %s", n)
		}
	}
	// ExpandTool must not alias the profile's slice: a caller appending to
	// one request's cmd cannot change the next request's.
	a, _ := ExpandTool(toolReq("agent", "claude", ""))
	a.Cmd[0] = "mutated"
	if ToolProfiles["claude"].Interactive[0] != "claude" {
		t.Fatal("ExpandTool returned the profile's own slice")
	}
}

func toolsRow(at time.Time, kv map[string]string) *model.ToolCaps {
	return model.ParseToolCaps(kv, at)
}

func TestEligibleByTool(t *testing.T) {
	all := map[string]string{
		"tool.claude.present": "yes", "tool.claude.headless": "yes",
		"tool.codex.present": "yes", "tool.codex.headless": "no",
		"tool.agy.present":   "no",
		"tool.cline.present": "maybe", // outside the vocabulary: unknown
	}
	fresh := t0.Add(-30 * time.Second)
	cases := []struct {
		name   string
		tools  *model.ToolCaps
		req    model.Request
		reason string // "" = eligible
	}{
		{"claude headless ok", toolsRow(fresh, all), toolReq("agent", "claude", "p", "claude", "-p", "p"), ""},
		{"claude interactive ok", toolsRow(fresh, all), toolReq("agent", "claude", "", "claude"), ""},
		{"codex interactive ok (headless not needed)", toolsRow(fresh, all), toolReq("agent", "codex", "", "codex"), ""},
		{"codex prompt needs headless", toolsRow(fresh, all), toolReq("agent", "codex", "p", "codex", "exec", "p"), "tool codex not headless (have no)"},
		{"codex job needs headless", toolsRow(fresh, all), toolReq("job", "codex", "", "codex", "exec", "p"), "tool codex not headless (have no)"},
		{"agy absent", toolsRow(fresh, all), toolReq("agent", "agy", "", "agy"), "tool agy not present (have no)"},
		{"cline unknown", toolsRow(fresh, all), toolReq("agent", "cline", "", "cline"), "tool cline not present (have unknown)"},
		{"no facts", nil, toolReq("agent", "claude", "", "claude"), "tool facts absent"},
		{"stale facts", toolsRow(t0.Add(-model.LabelsFreshFor-time.Minute), all), toolReq("agent", "claude", "", "claude"), "tool facts stale"},
		{"future facts", toolsRow(t0.Add(time.Hour), all), toolReq("agent", "claude", "", "claude"), "tool facts stale"},
		{"no tool, no check", nil, toolReq("agent", "", "", "make"), ""},
	}
	for _, tc := range cases {
		snap := snapOf("node-1")
		snap.Tools = tc.tools
		c := Eligible(snap, tc.req, t0, okReceipt("node-1"))
		if tc.reason == "" {
			if !c.Eligible {
				t.Errorf("%s: rejected: %v", tc.name, c.Reasons)
			}
			continue
		}
		if c.Eligible || c.Cause != "tool" || !strings.Contains(strings.Join(c.Reasons, "; "), tc.reason) {
			t.Errorf("%s: eligible=%v cause=%q reasons=%v, want %q", tc.name, c.Eligible, c.Cause, c.Reasons, tc.reason)
		}
	}
}

// TestDecideByTool: among two otherwise equal hosts, a request by tool goes to
// the one that has it.
func TestDecideByTool(t *testing.T) {
	a, b := snapOf("node-1"), snapOf("node-2")
	a.Tools = toolsRow(t0.Add(-time.Minute), map[string]string{"tool.codex.present": "no"})
	b.Tools = toolsRow(t0.Add(-time.Minute), map[string]string{"tool.codex.present": "yes", "tool.codex.headless": "yes"})
	dec := Decide([]model.HostSnapshot{a, b}, toolReq("job", "codex", "p", "codex", "exec", "p"), t0, okReceipt)
	if dec.Chosen != "node-2" {
		t.Fatalf("chosen %q, want node-2: %+v", dec.Chosen, dec.Candidates)
	}
}

// TestEligibleByToolCanary: a failed agy canary refuses the host with its
// reason; ok, or no canary reported, does not.
func TestEligibleByToolCanary(t *testing.T) {
	base := map[string]string{"tool.agy.present": "yes", "tool.agy.headless": "yes"}
	with := func(kv map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range kv {
			m[k] = v
		}
		return m
	}
	fresh := t0.Add(-30 * time.Second)
	cases := []struct {
		name   string
		facts  map[string]string
		reason string
	}{
		{"no canary", base, ""},
		{"canary ok", with(map[string]string{"tool.agy.canary": "ok", "tool.agy.default_model": "no"}), ""},
		{"canary auth", with(map[string]string{"tool.agy.canary": "fail", "tool.agy.canary_reason": "auth"}), "tool agy canary failed (auth)"},
		{"canary bad reason", with(map[string]string{"tool.agy.canary": "fail", "tool.agy.canary_reason": "zzz"}), "tool agy canary failed (other)"},
		{"canary junk state", with(map[string]string{"tool.agy.canary": "maybe"}), ""},
	}
	for _, tc := range cases {
		snap := snapOf("node-1")
		snap.Tools = toolsRow(fresh, tc.facts)
		c := Eligible(snap, toolReq("agent", "agy", "p", "agy", "-p", "p"), t0, okReceipt("node-1"))
		if tc.reason == "" {
			if !c.Eligible {
				t.Errorf("%s: rejected: %v", tc.name, c.Reasons)
			}
			continue
		}
		if c.Eligible || c.Cause != "tool" || !strings.Contains(strings.Join(c.Reasons, "; "), tc.reason) {
			t.Errorf("%s: eligible=%v cause=%q reasons=%v, want %q", tc.name, c.Eligible, c.Cause, c.Reasons, tc.reason)
		}
	}
}

// TestEligibleByCodexCanary: a host whose codex canary failed (the
// account is walled) is refused for tool=codex with the reason, and still takes
// tool=claude; an ok canary, or none, does not refuse; Decide routes the codex
// request to the unwalled host.
func TestEligibleByCodexCanary(t *testing.T) {
	facts := func(kv map[string]string) map[string]string {
		m := map[string]string{
			"tool.claude.present": "yes", "tool.claude.headless": "yes",
			"tool.codex.present": "yes", "tool.codex.headless": "yes",
		}
		for k, v := range kv {
			m[k] = v
		}
		return m
	}
	walled := facts(map[string]string{
		"tool.codex.canary": "fail", "tool.codex.canary_reason": "quota",
		"tool.codex.canary_at": "2026-11-14T20:00:00Z", "tool.codex.canary_resets_at": "2026-11-14T23:00:00Z",
	})
	fresh := t0.Add(-30 * time.Second)
	cases := []struct {
		name   string
		facts  map[string]string
		req    model.Request
		reason string
	}{
		{"codex walled, interactive", walled, toolReq("agent", "codex", "", "codex"), "tool codex canary failed (quota)"},
		{"codex walled, headless", walled, toolReq("agent", "codex", "p", "codex", "exec", "p"), "tool codex canary failed (quota)"},
		{"claude on the walled codex host", walled, toolReq("agent", "claude", "p", "claude", "-p", "p"), ""},
		{"codex canary ok", facts(map[string]string{"tool.codex.canary": "ok"}), toolReq("agent", "codex", "", "codex"), ""},
		{"codex no canary (absence is not a refusal)", facts(nil), toolReq("agent", "codex", "", "codex"), ""},
	}
	for _, tc := range cases {
		snap := snapOf("node-4")
		snap.Tools = toolsRow(fresh, tc.facts)
		c := Eligible(snap, tc.req, t0, okReceipt("node-4"))
		if tc.reason == "" {
			if !c.Eligible {
				t.Errorf("%s: rejected: %v", tc.name, c.Reasons)
			}
			continue
		}
		if c.Eligible || c.Cause != "tool" || !strings.Contains(strings.Join(c.Reasons, "; "), tc.reason) {
			t.Errorf("%s: eligible=%v cause=%q reasons=%v, want %q", tc.name, c.Eligible, c.Cause, c.Reasons, tc.reason)
		}
	}
	a, b := snapOf("node-4"), snapOf("node-5")
	a.Tools = toolsRow(fresh, walled)
	b.Tools = toolsRow(fresh, facts(map[string]string{"tool.codex.canary": "ok"}))
	if dec := Decide([]model.HostSnapshot{a, b}, toolReq("agent", "codex", "", "codex"), t0, okReceipt); dec.Chosen != "node-5" {
		t.Fatalf("chosen %q, want node-5 (node-4 is walled): %+v", dec.Chosen, dec.Candidates)
	}
}
