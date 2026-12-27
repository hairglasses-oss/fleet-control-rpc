package model

import (
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

// Session deadline. A RUNNING agent placement
// has a soft deadline: its renewed deadline_at, else started_at plus
// SessionDeadlineDefault (the standard's "12 h wall clock unless renewed").
// Jobs have none: a job's ceiling is its max_runtime_s scope backstop.
//
// The controller only enforces the deadline when it runs with
// --session-deadline (FCP_SESSION_DEADLINE=1, default off): agents are then
// launched with the agent.AgentRuntimeCeiling scope backstop and a tick pass
// stops overdue sessions through the stop ladder, at most
// SessionDeadlineStopMax per pass. Off, the deadline is only shown and counted.
const (
	SessionDeadlineDefault = 12 * time.Hour
	// SessionDeadlineMargin keeps a renewed deadline this far under the
	// scope's hard ceiling (and a maintenance window's start), so the
	// controller's stop always comes before the scope's own RuntimeMaxSec.
	SessionDeadlineMargin = 30 * time.Minute
	// MinRenewS..MaxRenewS bound a renewal's for_s.
	MinRenewS = 60
	MaxRenewS = int(agent.AgentRuntimeCeiling / time.Second)
	// SessionDeadlineStopMax caps the stops one enforcement pass begins.
	SessionDeadlineStopMax = 3
	// SessionDeadlineGraceS is the stop ladder's grace for a deadline stop.
	SessionDeadlineGraceS = 60
	// SessionDeadlineRequester is the stop block's requested_by.
	SessionDeadlineRequester = "controller/session-deadline"
)

// SessionDeadlineOutcomes is the closed outcome vocabulary of
// fleet_session_deadline_stops_total: begun (a stop ladder started), capped
// (left running because the pass cap was reached) and error (the stop could
// not be recorded or its host read).
var SessionDeadlineOutcomes = []string{"begun", "capped", "error"}

// DeadlineView is the deadline block of a placement reply.
type DeadlineView struct {
	At       time.Time `json:"at"`
	Renewed  bool      `json:"renewed"`
	Past     bool      `json:"past"`
	Enforced bool      `json:"enforced"`
	// Ceiling is the scope's hard RuntimeMaxSec end: a renewal never goes
	// past Ceiling minus SessionDeadlineMargin.
	Ceiling time.Time `json:"ceiling"`
}

// SessionDeadline is the placement's effective soft deadline; false for a
// job or a placement that has not started.
func (p Placement) SessionDeadline() (time.Time, bool) {
	if p.Kind != agent.KindAgent || p.StartedAt == nil {
		return time.Time{}, false
	}
	if p.DeadlineAt != nil {
		return p.DeadlineAt.UTC(), true
	}
	return p.StartedAt.UTC().Add(SessionDeadlineDefault), true
}

// ScopeCeiling is when the placement's scope reaches its RuntimeMaxSec: the
// value in the launch argv the agent ran, else agent.ScopeRuntimeMax (an
// older launch record, or none). Zero when the placement has not started.
func (p Placement) ScopeCeiling() time.Time {
	if p.StartedAt == nil {
		return time.Time{}
	}
	return p.StartedAt.UTC().Add(launchRuntimeMax(p.Launch))
}

// launchRuntimeMax reads RuntimeMaxSec= from a launch argv.
func launchRuntimeMax(lr *agent.LaunchResult) time.Duration {
	if lr != nil {
		for _, a := range lr.Argv {
			v, ok := strings.CutPrefix(a, "RuntimeMaxSec=")
			if !ok {
				continue
			}
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				return time.Duration(n) * time.Second
			}
		}
	}
	return agent.ScopeRuntimeMax
}

// Deadline is the reply's deadline block at now; nil when the placement has
// no soft deadline.
func (p Placement) Deadline(now time.Time, enforced bool) *DeadlineView {
	at, ok := p.SessionDeadline()
	if !ok {
		return nil
	}
	return &DeadlineView{At: at, Renewed: p.DeadlineAt != nil, Past: !now.Before(at), Enforced: enforced, Ceiling: p.ScopeCeiling()}
}

// PastDeadline reports whether p is a RUNNING agent past its soft deadline.
func (p Placement) PastDeadline(now time.Time) bool {
	if p.State != PlRunning {
		return false
	}
	at, ok := p.SessionDeadline()
	return ok && !now.Before(at)
}
