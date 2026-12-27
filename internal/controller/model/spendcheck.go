package model

import "time"

// SpendCheckRow is one final provider spend reading and its independent
// valuation (internal/accounting/prices.go). Nil means unknown.
type SpendCheckRow struct {
	PlacementID  string
	Provider     string
	AccountSlot  string
	ObservedAt   time.Time
	ReportedUSD  *float64
	Source       *string
	CheckUSD     *float64
	CheckBasis   *string // nil: written before the check existed
	PriceVersion *string
}
