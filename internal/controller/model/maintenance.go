package model

import "time"

// Maintenance windows: an operator books a window on one host; the
// controller refuses placements whose run could overlap it, drains the host a
// lead time before it starts (the drain notifier then tells the host's
// sessions) and returns the host to active when it ends.
const (
	// MaintenanceHorizon is how far ahead a window refuses placements. Every
	// placed scope carries a RuntimeMaxSec backstop of agent.ScopeRuntimeMax
	// (12 h 30 min; a test keeps the two equal), so a placement made now can
	// still be running that long from now: a window that starts sooner than
	// this refuses it.
	MaintenanceHorizon = 12*time.Hour + 30*time.Minute

	DefaultMaintenanceDrainLead = 30 * time.Minute
	MaxMaintenanceDrainLead     = 24 * time.Hour
	MaxMaintenanceLength        = 7 * 24 * time.Hour
	MaxMaintenanceAhead         = 30 * 24 * time.Hour
	MaxOpenMaintenance          = 100
	MaxMaintenanceReason        = 200
	// MaintenanceStartSlack is how far in the past a start may lie when the
	// window is booked (clock skew between the caller and the controller).
	MaintenanceStartSlack = time.Minute
	// MaintenanceBackfillMargin is added to a job's declared runtime:
	// the scope's 60 s stop window plus a minute of launch latency.
	MaintenanceBackfillMargin = 2 * time.Minute
	// MinMaxRuntimeS bounds a request's max_runtime_s from below; the upper
	// bound is MaintenanceHorizon (the scope backstop).
	MinMaxRuntimeS = 60
)

// Maintenance window states (MaintenanceWindow.State).
const (
	MaintScheduled = "scheduled" // before the drain lead
	MaintDraining  = "draining"  // inside the drain lead, before start
	MaintActive    = "active"    // start <= now < end
	MaintEnded     = "ended"     // now >= end
	MaintCancelled = "cancelled"
)

// MaintenanceWindow is one booked window. DrainedAt is when the controller
// first acted on the window's drain; DrainOwned says the controller moved an
// active host to draining for it (only then does it return the host to
// active at the end). ReleasedAt is when the controller finished with the
// window; ReleaseNote says what it did then.
type MaintenanceWindow struct {
	ID          string     `json:"id"`
	Hid         string     `json:"hid"`
	Start       time.Time  `json:"start"`
	End         time.Time  `json:"end"`
	Reason      string     `json:"reason"`
	DrainLeadS  int        `json:"drain_lead_s"`
	Notify      bool       `json:"notify"`
	CreatedBy   string     `json:"created_by"`
	CreatedAt   time.Time  `json:"created_at"`
	CancelledAt *time.Time `json:"cancelled_at"`
	CancelledBy string     `json:"cancelled_by,omitempty"`
	DrainedAt   *time.Time `json:"drained_at"`
	DrainOwned  bool       `json:"drain_owned"`
	ReleasedAt  *time.Time `json:"released_at"`
	ReleaseNote string     `json:"release_note,omitempty"`
}

// DrainAt is when the controller drains the host for the window.
func (m MaintenanceWindow) DrainAt() time.Time {
	return m.Start.Add(-time.Duration(m.DrainLeadS) * time.Second)
}

// Open says the controller has not finished with the window.
func (m MaintenanceWindow) Open() bool { return m.ReleasedAt == nil }

// Over says the window needs no more placement refusals and its drain, if
// any, can be released: cancelled, or at or past its end.
func (m MaintenanceWindow) Over(now time.Time) bool {
	return m.CancelledAt != nil || !now.Before(m.End)
}

// State is the window's state at now.
func (m MaintenanceWindow) State(now time.Time) string {
	switch {
	case m.CancelledAt != nil:
		return MaintCancelled
	case !now.Before(m.End):
		return MaintEnded
	case !now.Before(m.Start):
		return MaintActive
	case !now.Before(m.DrainAt()):
		return MaintDraining
	}
	return MaintScheduled
}

// Blocks says the window refuses a placement made at now with no declared
// runtime: it is neither cancelled nor over, and it starts within
// MaintenanceHorizon (or already has).
func (m MaintenanceWindow) Blocks(now time.Time) bool { return m.BlocksRun(now, 0) }

// BlocksRun is Blocks for a run that declares its runtime ceiling: the
// window refuses it only when it starts within runtime plus
// MaintenanceBackfillMargin (never more than MaintenanceHorizon). runtime 0
// means undeclared.
func (m MaintenanceWindow) BlocksRun(now time.Time, runtime time.Duration) bool {
	horizon := MaintenanceHorizon
	if runtime > 0 && runtime+MaintenanceBackfillMargin < horizon {
		horizon = runtime + MaintenanceBackfillMargin
	}
	return m.CancelledAt == nil && now.Before(m.End) && m.Start.Sub(now) < horizon
}

// MaintenanceDrainReason is the host state_reason a window's drain writes; the
// end-of-window release returns the host to active only while its reason is
// still this one (a person who re-drained it in between keeps the drain).
func MaintenanceDrainReason(m MaintenanceWindow) string {
	return "maintenance " + m.ID + ": " + m.Reason
}

// MaintenanceOverlaps says two windows on one host share any instant.
func MaintenanceOverlaps(a, b MaintenanceWindow) bool {
	return a.Hid == b.Hid && a.Start.Before(b.End) && b.Start.Before(a.End)
}
