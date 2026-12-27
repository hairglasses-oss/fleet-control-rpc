package api

import (
	"context"
	"regexp"
	"strconv"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// ToolCapsReader is implemented by a store that keeps the per-host tool.*
// probe facts (internal/probe/toolcaps.go). It returns the facts as the
// agent sent them (filtered to the key vocabulary) and when they were received.
type ToolCapsReader interface {
	ToolCapsFacts(ctx context.Context, hid string) (facts map[string]string, receivedAt time.Time, found bool, err error)
}

// toolCapsFreshFor is how long a tool reading counts: three probe cycles.
const toolCapsFreshFor = model.LabelsFreshFor

// toolCapsNames is the fixed tool vocabulary (probe.ToolNames). The controller
// keeps its own copy because the report is remote text.
var toolCapsNames = []string{"claude", "codex", "agy", "cline"}

var toolCapsVersionRE = regexp.MustCompile(`^[0-9][0-9A-Za-z.+-]{0,31}$`)

const (
	toolCapsAbsent   = "absent"
	toolCapsObserved = "observed"

	toolYes     = "yes"
	toolNo      = "no"
	toolUnknown = "unknown"
)

// toolCapView is one tool on one host. version, headless and checked_at say
// something only when present is yes; otherwise they are null / unknown.
type toolCapView struct {
	Present   string     `json:"present"`  // yes | no | unknown
	Version   *string    `json:"version"`  // first token of --version, null if it did not parse
	Headless  string     `json:"headless"` // yes | no | unknown (marker in --help)
	CheckedAt *time.Time `json:"checked_at"`
	// Canary (agy, codex; omitted when the host reported none).
	Canary *toolCanaryView `json:"canary,omitempty"`
}

// toolCanaryView is the agy canary (`agy models`, an authenticated listing
// that runs no turn) or the codex canary (the launcher's read-only usage
// gate).
type toolCanaryView struct {
	State        string     `json:"state"` // ok | fail
	At           *time.Time `json:"at"`
	Reason       string     `json:"reason,omitempty"`        // fail: agy auth | quota | network | no-models | other; codex quota
	Models       *int       `json:"models,omitempty"`        // ok: models the account lists
	DefaultModel string     `json:"default_model,omitempty"` // ok: yes | no (fleet default listed)
	// ResetsAt is the codex primary window reset (fail only, when reported).
	ResetsAt *time.Time `json:"resets_at,omitempty"`
}

// toolCapsView is a host's capability row. tools is null unless state is
// observed; complete is true when the row is fresh and every tool's presence
// (and, for a present tool, its headless flag) is known.
type toolCapsView struct {
	State      string                 `json:"state"` // absent | observed
	ReceivedAt *time.Time             `json:"received_at"`
	Stale      bool                   `json:"stale"`
	Complete   bool                   `json:"complete"`
	Tools      map[string]toolCapView `json:"tools"`
	// Invalid counts reported values the controller refused (they read as
	// unknown or null).
	Invalid int `json:"invalid,omitempty"`
	// OpSA is the host's op-sa route: what placement of a request with
	// op:// env reads. Null when the host reported nothing about it (an
	// agent older than the op-sa preflight).
	OpSA *opSAView `json:"op_sa"`
}

// opSAView is secret.op_sa.{ready,reason}; reason is set unless ready is yes.
type opSAView struct {
	Ready  string `json:"ready"` // yes | no | unknown
	Reason string `json:"reason,omitempty"`
}

func toolTriState(v string) (string, bool) {
	switch v {
	case toolYes, toolNo, toolUnknown:
		return v, true
	}
	return toolUnknown, false
}

// toolCapsOf validates a stored group.
func toolCapsOf(facts map[string]string, at time.Time, found bool, now time.Time) *toolCapsView {
	if !found {
		return &toolCapsView{State: toolCapsAbsent}
	}
	at = at.UTC()
	v := &toolCapsView{
		State:      toolCapsObserved,
		ReceivedAt: &at,
		Stale:      now.Sub(at) > toolCapsFreshFor,
		Tools:      map[string]toolCapView{},
	}
	complete := !v.Stale
	for _, name := range toolCapsNames {
		p := "tool." + name + "."
		c := toolCapView{Present: toolUnknown, Headless: toolUnknown}
		if raw, ok := facts[p+"present"]; ok {
			var good bool
			if c.Present, good = toolTriState(raw); !good {
				v.Invalid++
			}
		}
		if c.Present == toolYes {
			if raw, ok := facts[p+"headless"]; ok {
				var good bool
				if c.Headless, good = toolTriState(raw); !good {
					v.Invalid++
				}
			}
			if raw, ok := facts[p+"version"]; ok {
				if toolCapsVersionRE.MatchString(raw) {
					s := raw
					c.Version = &s
				} else {
					v.Invalid++
				}
			}
			if raw, ok := facts[p+"checked_at"]; ok {
				if t, err := time.Parse(time.RFC3339, raw); err == nil && !t.After(now.Add(time.Minute)) {
					t = t.UTC()
					c.CheckedAt = &t
				} else {
					v.Invalid++
				}
			}
			if raw, ok := facts[p+"canary"]; ok {
				var bad int
				c.Canary, bad = toolCanaryOf(facts, name, p, raw, now)
				v.Invalid += bad
			}
		}
		if c.Present == toolUnknown || (c.Present == toolYes && c.Headless == toolUnknown) {
			complete = false
		}
		v.Tools[name] = c
	}
	v.Complete = complete
	if raw, ok := facts["secret.op_sa.ready"]; ok {
		o := &opSAView{}
		var good bool
		if o.Ready, good = toolTriState(raw); !good {
			v.Invalid++
		}
		if o.Ready != toolYes {
			o.Reason = "unobservable"
			if r := facts["secret.op_sa.reason"]; model.IsOpSAReason(r) {
				o.Reason = r
			} else {
				v.Invalid++
			}
		}
		v.OpSA = o
	}
	return v
}

// toolCanaryOf validates one tool's canary keys; nil when the state itself is
// outside the vocabulary. bad counts refused values.
func toolCanaryOf(facts map[string]string, name, p, state string, now time.Time) (*toolCanaryView, int) {
	bad := 0
	if state != model.CanaryOK && state != model.CanaryFail {
		return nil, 1
	}
	cv := &toolCanaryView{State: state}
	if raw, ok := facts[p+"canary_at"]; ok {
		if t, err := time.Parse(time.RFC3339, raw); err == nil && !t.After(now.Add(time.Minute)) {
			t = t.UTC()
			cv.At = &t
		} else {
			bad++
		}
	}
	if state == model.CanaryFail {
		cv.Reason = "other"
		if r := facts[p+"canary_reason"]; name == "codex" && r == "quota" || name != "codex" && model.IsCanaryReason(r) {
			cv.Reason = r
		} else {
			bad++
		}
		if raw, ok := facts[p+"canary_resets_at"]; ok && name == "codex" {
			if t, err := time.Parse(time.RFC3339, raw); err == nil {
				t = t.UTC()
				cv.ResetsAt = &t
			} else {
				bad++
			}
		}
		return cv, bad
	}
	if name == "codex" {
		return cv, bad // no models or default_model key exists for codex
	}
	if raw, ok := facts[p+"models"]; ok {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n < 10000 {
			cv.Models = &n
		} else {
			bad++
		}
	}
	if raw, ok := facts[p+"default_model"]; ok {
		if raw == toolYes || raw == toolNo {
			cv.DefaultModel = raw
		} else {
			bad++
		}
	}
	return cv, bad
}

func (s *Server) toolCapsFor(ctx context.Context, hid string, now time.Time) (*toolCapsView, error) {
	r, ok := s.Store.(ToolCapsReader)
	if !ok {
		return nil, nil
	}
	facts, at, found, err := r.ToolCapsFacts(ctx, hid)
	if err != nil {
		return nil, err
	}
	return toolCapsOf(facts, at, found, now), nil
}

// needsToolCaps says whether placing req reads the tool fact group: a request
// by tool, or one whose env carries op:// references, which needs the
// host's op-sa route (secret.op_sa.* rides in the same group).
func needsToolCaps(req model.Request) bool {
	return req.Tool != "" || (agent.LaunchSpec{Env: req.Env}).HasSecretRefs()
}

// fillToolCaps sets each snapshot's Tools from the stored facts. A
// host with no stored row keeps nil (placement by tool rejects it); a store
// without a ToolCapsReader fills nothing, so every request by tool is refused
// on every host rather than placed on an unproven one. A read failure is
// returned.
func (s *Server) fillToolCaps(ctx context.Context, snaps []model.HostSnapshot) error {
	r, ok := s.Store.(ToolCapsReader)
	if !ok {
		return nil
	}
	for i := range snaps {
		facts, at, found, err := r.ToolCapsFacts(ctx, snaps[i].Host.Hid)
		if err != nil {
			return err
		}
		if found {
			snaps[i].Tools = model.ParseToolCaps(facts, at)
		}
	}
	return nil
}
