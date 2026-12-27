package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type tcStore struct {
	*fakeStore
	facts map[string]map[string]string
	at    map[string]time.Time
}

func (s *tcStore) ToolCapsFacts(_ context.Context, hid string) (map[string]string, time.Time, bool, error) {
	f, ok := s.facts[hid]
	return f, s.at[hid], ok, nil
}

func tcFull() map[string]string {
	at := t0.Add(-time.Hour).Format(time.RFC3339)
	return map[string]string{
		"tool.claude.present": "yes", "tool.claude.version": "2.1.323", "tool.claude.headless": "yes", "tool.claude.checked_at": at,
		"tool.codex.present": "yes", "tool.codex.version": "0.167.2", "tool.codex.headless": "yes", "tool.codex.checked_at": at,
		"tool.agy.present": "yes", "tool.agy.version": "1.5.8", "tool.agy.headless": "yes", "tool.agy.checked_at": at,
		"tool.cline.present": "no",
	}
}

func TestToolCapsOfValidates(t *testing.T) {
	now := t0
	v := toolCapsOf(tcFull(), now.Add(-time.Minute), true, now)
	if v.State != "observed" || v.Stale || !v.Complete || v.Invalid != 0 {
		t.Fatalf("full row: %+v", v)
	}
	if c := v.Tools["claude"]; c.Present != "yes" || c.Version == nil || *c.Version != "2.1.323" || c.Headless != "yes" || c.CheckedAt == nil {
		t.Fatalf("claude: %+v", c)
	}
	if c := v.Tools["cline"]; c.Present != "no" || c.Version != nil || c.Headless != "unknown" || c.CheckedAt != nil {
		t.Fatalf("cline (absent tool): %+v", c)
	}

	// Remote text that breaks the vocabulary reads as unknown/null and counts.
	bad := tcFull()
	bad["tool.claude.present"] = "maybe"
	bad["tool.codex.version"] = "1.0; rm -rf"
	bad["tool.codex.checked_at"] = t0.Add(time.Hour).Format(time.RFC3339) // in the future
	bad["tool.agy.headless"] = "sometimes"
	v = toolCapsOf(bad, now, true, now)
	if v.Invalid != 4 || v.Complete {
		t.Fatalf("bad row: invalid=%d complete=%v", v.Invalid, v.Complete)
	}
	if v.Tools["claude"].Present != "unknown" || v.Tools["codex"].Version != nil || v.Tools["codex"].CheckedAt != nil || v.Tools["agy"].Headless != "unknown" {
		t.Fatalf("bad row tools: %+v", v.Tools)
	}

	// A missing tool is unknown, which makes the row incomplete.
	part := tcFull()
	delete(part, "tool.cline.present")
	if v := toolCapsOf(part, now, true, now); v.Complete || v.Tools["cline"].Present != "unknown" {
		t.Fatalf("partial row: %+v", v)
	}
	// A present tool with an unknown headless flag is incomplete too.
	part = tcFull()
	part["tool.agy.headless"] = "unknown"
	if v := toolCapsOf(part, now, true, now); v.Complete {
		t.Fatalf("unknown headless must not be complete: %+v", v)
	}
	// Stale: older than three probe cycles.
	if v := toolCapsOf(tcFull(), now.Add(-toolCapsFreshFor-time.Second), true, now); !v.Stale || v.Complete {
		t.Fatalf("stale row: %+v", v)
	}
	if v := toolCapsOf(nil, time.Time{}, false, now); v.State != "absent" || v.Tools != nil || v.ReceivedAt != nil {
		t.Fatalf("absent row: %+v", v)
	}
}

func TestToolCapsRoutes(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	mk := func(hid string) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: model.TagAgentHost, State: model.HostActive}}
	}
	r.store.snaps = []model.HostSnapshot{mk("node-1"), mk("node-2")}
	r.srv.Store = &tcStore{
		fakeStore: r.store,
		facts:     map[string]map[string]string{"node-1": tcFull()}, // node-2 reports nothing
		at:        map[string]time.Time{"node-1": t0.Add(-time.Minute)},
	}
	for _, path := range []string{"/v1/hosts", "/v1/fleet"} {
		doc := getDoc(t, r, path, addrMobile, 200)
		hosts := doc["hosts"].([]any)
		a, ok := hosts[0].(map[string]any)["tools"].(map[string]any)
		if !ok {
			t.Fatalf("%s: no tools object on node-1: %v", path, hosts[0])
		}
		claude := a["tools"].(map[string]any)["claude"].(map[string]any)
		if a["state"] != "observed" || a["complete"] != true || claude["version"] != "2.1.323" || claude["headless"] != "yes" {
			t.Errorf("%s node-1 tools: %v", path, a)
		}
		b := hosts[1].(map[string]any)["tools"].(map[string]any)
		if b["state"] != "absent" || b["tools"] != nil {
			t.Errorf("%s node-2 tools must be absent: %v", path, b)
		}
		if path == "/v1/fleet" {
			if n := doc["counts"].(map[string]any)["tools_complete"]; n != float64(1) {
				t.Errorf("counts.tools_complete = %v, want 1", n)
			}
		}
	}
}

func TestToolCapsNoReader(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{{Host: model.Host{Hid: "node-1", RegistryName: "a1", Tag: model.TagAgentHost, State: model.HostActive}}}
	hosts := getDoc(t, r, "/v1/hosts", addrMobile, 200)["hosts"].([]any)
	if _, ok := hosts[0].(map[string]any)["tools"]; ok {
		t.Error("tools present on /v1/hosts without a reader")
	}
	fl := getDoc(t, r, "/v1/fleet", addrMobile, 200)["hosts"].([]any)
	if v, ok := fl[0].(map[string]any)["tools"]; !ok || v != nil {
		t.Errorf("fleet tools = %v (present=%v), want null", v, ok)
	}
}

// TestRunByTool: a request by tool and prompt reaches the placer with
// the cmd built from the profile and every snapshot's Tools filled from the
// stored facts; the launch gets that cmd; the reply echoes the tool but
// never the prompt.
func TestRunByTool(t *testing.T) {
	l := &fakeLauncher{}
	r := rigWithHost(t, l, chosen("node-2"))
	r.srv.Store = &tcStore{
		fakeStore: r.store,
		facts:     map[string]map[string]string{"node-2": tcFull()},
		at:        map[string]time.Time{"node-2": t0.Add(-time.Minute)},
	}
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		delete(m, "cmd")
		m["tool"], m["prompt"] = "codex", "secret-ish prompt text"
	}))
	if w.Code != 200 && w.Code != 201 && w.Code != 202 {
		t.Fatalf("code %d %s", w.Code, w.Body.String())
	}
	want := []string{"codex", "exec", "-m", "gpt-6-astra", "-c", "model_reasoning_effort=high", "secret-ish prompt text"}
	if len(r.placer.reqs) != 1 || strings.Join(r.placer.reqs[0].Cmd, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("placer req cmd = %q, want %q", r.placer.reqs[0].Cmd, want)
	}
	if s := r.placer.snaps[0]; len(s) != 1 || s[0].Tools == nil || s[0].Tools.Tools["codex"].Present != model.ToolYes {
		t.Fatalf("snapshot tools not filled: %+v", s)
	}
	if len(l.specs) != 1 || strings.Join(l.specs[0].Cmd, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("launch cmd = %v", l.specs)
	}
	body := w.Body.String()
	if strings.Contains(body, "secret-ish") {
		t.Fatalf("reply echoes the prompt: %s", body)
	}
	if decode(t, w)["request"].(map[string]any)["tool"] != "codex" {
		t.Fatalf("reply request.tool missing: %s", body)
	}
}

func TestRunByToolRefusals(t *testing.T) {
	for name, mut := range map[string]func(m map[string]any){
		"prompt needs a tool":           func(m map[string]any) { delete(m, "cmd"); m["prompt"] = "x" },
		"unknown tool":                  func(m map[string]any) { delete(m, "cmd"); m["tool"] = "gemini" },
		"cmd is empty (or name a tool)": func(m map[string]any) { delete(m, "cmd") },
		"but tool is codex":             func(m map[string]any) { m["tool"] = "codex" }, // cmd[0] is claude
	} {
		r := rigWithHost(t, &fakeLauncher{}, chosen("node-2"))
		w := r.do("POST", "/v1/run", addrNode1, runReq(mut))
		if w.Code != 400 || !strings.Contains(w.Body.String(), name) {
			t.Errorf("%s: code %d body %s", name, w.Code, w.Body.String())
		}
		if len(r.placer.reqs) != 0 {
			t.Errorf("%s: a refused request reached the placer", name)
		}
	}
}

// TestRunWithoutToolSkipsToolFacts: a request with no tool reads no tool facts.
func TestRunWithoutToolSkipsToolFacts(t *testing.T) {
	r := rigWithHost(t, &fakeLauncher{}, chosen("node-2"))
	r.srv.Store = &tcStore{fakeStore: r.store, facts: map[string]map[string]string{"node-2": tcFull()}, at: map[string]time.Time{"node-2": t0}}
	r.do("POST", "/v1/run", addrNode1, runReq(nil))
	if len(r.placer.snaps) != 1 || r.placer.snaps[0][0].Tools != nil {
		t.Fatalf("tool facts filled for a request with no tool")
	}
}

// TestToolCapsCanaryView: the agy canary is validated and shown; a value
// outside the vocabulary is counted and read conservatively.
func TestToolCapsCanaryView(t *testing.T) {
	now := t0
	ok := tcFull()
	ok["tool.agy.canary"], ok["tool.agy.canary_at"] = "ok", t0.Add(-time.Hour).Format(time.RFC3339)
	ok["tool.agy.models"], ok["tool.agy.default_model"] = "41", "yes"
	v := toolCapsOf(ok, now.Add(-time.Minute), true, now)
	c := v.Tools["agy"].Canary
	if v.Invalid != 0 || c == nil || c.State != "ok" || c.Models == nil || *c.Models != 41 || c.DefaultModel != "yes" || c.At == nil || c.Reason != "" {
		t.Fatalf("ok canary: %+v invalid=%d", c, v.Invalid)
	}
	if v.Tools["claude"].Canary != nil {
		t.Fatalf("claude has a canary view")
	}
	fail := tcFull()
	fail["tool.agy.canary"], fail["tool.agy.canary_reason"] = "fail", "bogus"
	fail["tool.agy.canary_at"] = t0.Add(time.Hour).Format(time.RFC3339) // future
	v = toolCapsOf(fail, now.Add(-time.Minute), true, now)
	c = v.Tools["agy"].Canary
	if c == nil || c.State != "fail" || c.Reason != "other" || c.At != nil || v.Invalid != 2 {
		t.Fatalf("fail canary: %+v invalid=%d", c, v.Invalid)
	}
	junk := tcFull()
	junk["tool.agy.canary"] = "maybe"
	if v = toolCapsOf(junk, now.Add(-time.Minute), true, now); v.Tools["agy"].Canary != nil || v.Invalid != 1 {
		t.Fatalf("junk canary state: %+v invalid=%d", v.Tools["agy"].Canary, v.Invalid)
	}
}

// TestToolCapsCodexCanaryView: the codex canary renders like agy's, plus
// resets_at on a fail; the reason vocabulary is quota only; a codex ok carries
// no model count.
func TestToolCapsCodexCanaryView(t *testing.T) {
	now := t0
	at := t0.Add(-time.Hour).Format(time.RFC3339)
	reset := t0.Add(2 * time.Hour).Format(time.RFC3339)
	fail := tcFull()
	fail["tool.codex.canary"], fail["tool.codex.canary_reason"] = "fail", "quota"
	fail["tool.codex.canary_at"], fail["tool.codex.canary_resets_at"] = at, reset
	v := toolCapsOf(fail, now.Add(-time.Minute), true, now)
	c := v.Tools["codex"].Canary
	if v.Invalid != 0 || c == nil || c.State != "fail" || c.Reason != "quota" || c.At == nil || c.ResetsAt == nil || c.ResetsAt.Format(time.RFC3339) != reset || c.Models != nil {
		t.Fatalf("codex fail canary: %+v invalid=%d", c, v.Invalid)
	}
	if v.Tools["agy"].Canary != nil || v.Tools["claude"].Canary != nil {
		t.Fatalf("a codex canary leaked onto another tool")
	}

	noReset := tcFull()
	noReset["tool.codex.canary"], noReset["tool.codex.canary_reason"], noReset["tool.codex.canary_at"] = "fail", "quota", at
	v = toolCapsOf(noReset, now.Add(-time.Minute), true, now)
	if c = v.Tools["codex"].Canary; c == nil || c.ResetsAt != nil || v.Invalid != 0 {
		t.Fatalf("fail without a reset: %+v invalid=%d", c, v.Invalid)
	}

	ok := tcFull()
	ok["tool.codex.canary"], ok["tool.codex.canary_at"] = "ok", at
	v = toolCapsOf(ok, now.Add(-time.Minute), true, now)
	if c = v.Tools["codex"].Canary; c == nil || c.State != "ok" || c.Reason != "" || c.ResetsAt != nil || c.Models != nil || v.Invalid != 0 {
		t.Fatalf("codex ok canary: %+v invalid=%d", c, v.Invalid)
	}

	// agy's reasons are not codex's: auth on codex is counted and read as other.
	bad := tcFull()
	bad["tool.codex.canary"], bad["tool.codex.canary_reason"], bad["tool.codex.canary_resets_at"] = "fail", "auth", "soon"
	v = toolCapsOf(bad, now.Add(-time.Minute), true, now)
	if c = v.Tools["codex"].Canary; c == nil || c.Reason != "other" || c.ResetsAt != nil || v.Invalid != 2 {
		t.Fatalf("bad codex fail: %+v invalid=%d", c, v.Invalid)
	}

	// agy still accepts its own vocabulary and ignores a stray reset.
	agy := tcFull()
	agy["tool.agy.canary"], agy["tool.agy.canary_reason"], agy["tool.agy.canary_resets_at"] = "fail", "network", reset
	v = toolCapsOf(agy, now.Add(-time.Minute), true, now)
	if c = v.Tools["agy"].Canary; c == nil || c.Reason != "network" || c.ResetsAt != nil || v.Invalid != 0 {
		t.Fatalf("agy fail: %+v invalid=%d", c, v.Invalid)
	}
}
