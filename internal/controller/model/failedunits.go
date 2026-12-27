package model

import "time"

// FailedUnitEpisode is one stored failed-unit episode: a systemd unit of
// a host and scope ("user" or "system") that entered the failed state at
// FirstSeen, was last observed failed at LastSeen, and left it at RecoveredAt
// (nil while open). Built by internal/controller/store/failedunits.go.
type FailedUnitEpisode struct {
	Hid             string
	Scope           string
	Unit            string
	FirstSeen       time.Time
	FirstSeenSource string // "systemd" or "controller"
	LastSeen        time.Time
	RecoveredAt     *time.Time
}
