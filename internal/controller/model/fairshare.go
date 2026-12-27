package model

import (
	"math"
	"time"
)

// Decayed fair share per requester. A requester is a placement's
// holder. Its usage is the seat-hours its placements held, each moment
// weighted by 0.5^(age/FairShareHalfLife), so a loop that held many seats
// yesterday counts half as much today. The queue pass orders waiting requests
// by FairShareScore: usage minus a wait-age bonus capped at
// FairShareAgeBonusCap, so a light requester goes first and a heavy one still
// rises as it waits.
const (
	FairShareHalfLife = 24 * time.Hour
	// FairShareWindow bounds the runs read: older than five half-lives, a
	// run weighs under 1/32 of its seat-hours.
	FairShareWindow          = 5 * FairShareHalfLife
	FairShareAgeBonusPerHour = 1.0 // seat-hours of credit per hour waited
	FairShareAgeBonusCap     = 8.0 // seat-hours
)

// HolderRun is one placement's seat occupancy: from Start to End, or to now
// while End is nil (still running).
type HolderRun struct {
	Holder string
	Start  time.Time
	End    *time.Time
}

// DecayedSeatHours sums each holder's runs, decayed to now. A run's weight is
// the exact integral of 0.5^((now-t)/H) over its interval, in hours. Runs
// that end before they start, or start after now, add nothing.
func DecayedSeatHours(runs []HolderRun, now time.Time) map[string]float64 {
	out := map[string]float64{}
	h := FairShareHalfLife.Hours()
	k := h / math.Ln2
	for _, r := range runs {
		end := now
		if r.End != nil && r.End.Before(now) {
			end = *r.End
		}
		if !r.Start.Before(end) {
			continue
		}
		ageEnd := now.Sub(end).Hours()
		ageStart := now.Sub(r.Start).Hours()
		out[r.Holder] += k * (math.Pow(0.5, ageEnd/h) - math.Pow(0.5, ageStart/h))
	}
	return out
}

// FairShareScore is the queue order key: lower goes first.
func FairShareScore(usage float64, waited time.Duration) float64 {
	bonus := math.Min(waited.Hours()*FairShareAgeBonusPerHour, FairShareAgeBonusCap)
	if bonus < 0 {
		bonus = 0
	}
	return usage - bonus
}
