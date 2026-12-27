package place

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Launch profiles by tool. A fleet.run.v1 request that names a tool and
// no cmd gets its cmd from here, with the fleet defaults (Codex gpt-6-astra at
// reasoning effort high; agy on gemini-3.8-flash-high). The bare tool name is
// resolved on the host by the tmux pane's login shell, the same way a job's
// `fleet-host-agent job-exec` is (the fleet launchers live in ~/.local/bin).

// Fleet model defaults used by the launch profiles.
const (
	CodexModel       = "gpt-6-astra"
	CodexEffort      = "high"
	AgyModel         = "gemini-4-carbon-high"
	MaxToolPromptLen = 32 << 10
)

// ToolProfile builds a tool's argv: Interactive for a person or a resumable
// agent session, Headless for one prompt run to completion.
type ToolProfile struct {
	Interactive []string
	Headless    func(prompt string) []string
}

// ToolProfiles maps every model.ToolNames entry to its launch profile.
var ToolProfiles = map[string]ToolProfile{
	"claude": {
		Interactive: []string{"claude"},
		Headless:    func(p string) []string { return []string{"claude", "-p", p} },
	},
	"codex": {
		Interactive: []string{"codex", "-m", CodexModel, "-c", "model_reasoning_effort=" + CodexEffort},
		Headless: func(p string) []string {
			return []string{"codex", "exec", "-m", CodexModel, "-c", "model_reasoning_effort=" + CodexEffort, p}
		},
	},
	"agy": {
		Interactive: []string{"agy", "--model", AgyModel},
		Headless:    func(p string) []string { return []string{"agy", "--model", AgyModel, "-p", p} },
	},
	"cline": {
		Interactive: []string{"cline"},
		Headless:    func(p string) []string { return []string{"cline", "-y", p} },
	},
}

// ExpandTool validates a request's tool and prompt and, when the request has
// no cmd, builds it from the tool's profile. A request with no tool is
// returned unchanged unless it carries a prompt (refused).
func ExpandTool(req model.Request) (model.Request, error) {
	if req.Tool == "" {
		if req.Prompt != "" {
			return req, fmt.Errorf("prompt needs a tool (one of %s)", strings.Join(model.ToolNames, ", "))
		}
		return req, nil
	}
	prof, ok := ToolProfiles[req.Tool]
	if !ok || !model.IsToolName(req.Tool) {
		return req, fmt.Errorf("unknown tool (want one of %s)", strings.Join(model.ToolNames, ", "))
	}
	if len(req.Cmd) > 0 {
		if req.Prompt != "" {
			return req, fmt.Errorf("prompt and cmd are exclusive: a prompt builds cmd from the tool profile")
		}
		if filepath.Base(req.Cmd[0]) != req.Tool {
			return req, fmt.Errorf("cmd[0] is %q but tool is %s", filepath.Base(req.Cmd[0]), req.Tool)
		}
		return req, nil
	}
	if req.Prompt == "" {
		if req.Kind == "job" {
			return req, fmt.Errorf("a job by tool needs a prompt: a job runs to completion, the interactive profile does not")
		}
		req.Cmd = append([]string(nil), prof.Interactive...)
		return req, nil
	}
	switch {
	case len(req.Prompt) > MaxToolPromptLen:
		return req, fmt.Errorf("prompt is longer than %d bytes", MaxToolPromptLen)
	case strings.HasPrefix(req.Prompt, "-"):
		return req, fmt.Errorf("prompt must not start with '-' (it would read as a flag)")
	case strings.ContainsRune(req.Prompt, 0):
		return req, fmt.Errorf("prompt contains a NUL byte")
	}
	req.Cmd = prof.Headless(req.Prompt)
	return req, nil
}

// ToolNeedsHeadless says whether a request by tool must find the tool
// headless-capable: a prompt run or a job.
func ToolNeedsHeadless(req model.Request) bool {
	return req.Prompt != "" || req.Kind == "job"
}

// toolReason is the eligibility verdict for req.Tool on snap; "" when the
// host can run it. No facts, stale facts, or unknown presence reject: an
// unproven tool is not evidence the tool is there.
func toolReason(snap model.HostSnapshot, req model.Request, now time.Time) string {
	if req.Tool == "" {
		return ""
	}
	t := snap.Tools
	switch {
	case t == nil:
		return "tool facts absent"
	case !t.Fresh(now):
		return "tool facts stale " + ageString(now.Sub(t.ReceivedAt))
	}
	c, ok := t.Tools[req.Tool]
	if !ok || c.Present != model.ToolYes {
		have := model.ToolUnknown
		if ok {
			have = c.Present
		}
		return fmt.Sprintf("tool %s not present (have %s)", req.Tool, have)
	}
	if ToolNeedsHeadless(req) && c.Headless != model.ToolYes {
		return fmt.Sprintf("tool %s not headless (have %s)", req.Tool, c.Headless)
	}
	// A host whose own canary for this tool failed cannot serve it
	// (agy: `agy models` refused). No canary reported is not a refusal.
	if c.Canary == model.CanaryFail {
		return fmt.Sprintf("tool %s canary failed (%s)", req.Tool, c.CanaryReason)
	}
	return ""
}
