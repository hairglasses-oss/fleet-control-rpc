package model

import "time"

// Tool capability facts as placement reads them (facts, placement by
// tool). The probe publishes tool.<name>.{present,version,headless,checked_at}
// (internal/probe/toolcaps.go); the store keeps them per host and the
// placement path parses them into a ToolCaps on HostSnapshot.Tools.

// ToolNames is the fixed tool vocabulary.
var ToolNames = []string{"claude", "codex", "agy", "cline"}

// Tri-state values of present and headless.
const (
	ToolYes     = "yes"
	ToolNo      = "no"
	ToolUnknown = "unknown"
)

// IsToolName reports whether name is in ToolNames.
func IsToolName(name string) bool {
	for _, n := range ToolNames {
		if n == name {
			return true
		}
	}
	return false
}

// ToolCap is one tool on one host. Headless says something only when Present
// is yes. Canary (agy, codex) is ok, fail, or "" when none was reported;
// CanaryReason is set only on fail.
type ToolCap struct {
	Present      string // yes | no | unknown
	Headless     string // yes | no | unknown
	Canary       string // ok | fail | ""
	CanaryReason string // auth | quota | network | no-models | other (fail only)
}

// Canary values and reasons (internal/probe/toolcaps.go).
const (
	CanaryOK   = "ok"
	CanaryFail = "fail"
)

// IsCanaryReason reports whether r is in the probe's reason vocabulary.
func IsCanaryReason(r string) bool {
	switch r {
	case "auth", "quota", "network", "no-models", "other":
		return true
	}
	return false
}

// ToolCaps is a host's tool row and when the controller received it.
type ToolCaps struct {
	ReceivedAt time.Time
	Tools      map[string]ToolCap // every ToolNames key
	// OpSA is the host's op-sa route (secret.op_sa.ready): yes | no |
	// unknown. OpSAReason is set unless OpSA is yes.
	OpSA       string
	OpSAReason string
}

// OpSAReasons is the controller's copy of the probe's secret.op_sa.reason
// vocabulary (internal/probe/opsa.go OpSAReasons; a test pins them equal).
var OpSAReasons = []string{
	"no-home", "no-op-sa", "no-op", "no-token", "token-symlink", "token-not-regular",
	"token-owner", "token-mode", "token-empty", "unobservable",
}

// IsOpSAReason reports whether r is in OpSAReasons.
func IsOpSAReason(r string) bool {
	for _, x := range OpSAReasons {
		if x == r {
			return true
		}
	}
	return false
}

// Fresh reports whether the row is within LabelsFreshFor of now.
func (t *ToolCaps) Fresh(now time.Time) bool {
	return t != nil && !t.ReceivedAt.After(now.Add(time.Minute)) && now.Sub(t.ReceivedAt) <= LabelsFreshFor
}

func toolTri(v string) string {
	switch v {
	case ToolYes, ToolNo:
		return v
	}
	return ToolUnknown
}

// ParseToolCaps validates a stored tool.* fact group: a value outside the
// vocabulary, or a missing key, reads as unknown.
func ParseToolCaps(facts map[string]string, receivedAt time.Time) *ToolCaps {
	t := &ToolCaps{ReceivedAt: receivedAt.UTC(), Tools: make(map[string]ToolCap, len(ToolNames))}
	for _, n := range ToolNames {
		c := ToolCap{Present: toolTri(facts["tool."+n+".present"]), Headless: ToolUnknown}
		if c.Present == ToolYes {
			c.Headless = toolTri(facts["tool."+n+".headless"])
			switch facts["tool."+n+".canary"] {
			case CanaryOK:
				c.Canary = CanaryOK
			case CanaryFail:
				c.Canary, c.CanaryReason = CanaryFail, "other"
				if r := facts["tool."+n+".canary_reason"]; IsCanaryReason(r) {
					c.CanaryReason = r
				}
			}
		}
		t.Tools[n] = c
	}
	t.OpSA = toolTri(facts["secret.op_sa.ready"])
	if t.OpSA != ToolYes {
		t.OpSAReason = "unobservable"
		if r := facts["secret.op_sa.reason"]; IsOpSAReason(r) {
			t.OpSAReason = r
		}
	}
	return t
}
