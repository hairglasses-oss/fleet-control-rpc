package accounting

// Spend reconciliation input. Provider dollars in the ledger are
// estimates, never invoices: a Claude Code result's total_cost_usd is the
// client's own list-price valuation of the session's tokens (its modelUsage
// entries say costBasis "list"), and Codex's estimatedUsageUsdMicros is named an
// estimate by the provider. The fleet's Claude seats are Max 20x subscriptions,
// so no per-session bill exists to reconcile against.
//
// The reconciliation gate therefore compares the reported Claude estimate with
// an independent recomputation from the same result's per-model token counts
// and the versioned list-price table below. A Codex report carries no token
// breakdown, so it is never checked: its basis says so, and it is counted, not
// passed.

import (
	"bytes"
	"encoding/json"
	"math"
)

// PriceVersion names the table below. Change it whenever a rate changes, so a
// stored check records which table produced it.
const PriceVersion = "claude-list-2026-11-03"

// PriceSource says where the rates come from.
const PriceSource = "Anthropic first-party list prices, $/MTok, as published in the claude-api skill bundled with Claude Code 2.1.323 (models table cached 2026-11-03; cache writes 1.25x input for 5-minute TTL and 2x for 1-hour TTL; cache reads as listed per model)"

// ReconcileTolerance is the relative difference the gate accepts.
const ReconcileTolerance = 0.05

// reconcileAbsFloor treats two values within this many dollars as equal, so a
// near-zero session does not fail on rounding.
const reconcileAbsFloor = 0.0001

// ModelPrice is one model's list price in dollars per million tokens.
type ModelPrice struct {
	Input, Output, CacheWrite5m, CacheWrite1h, CacheRead float64
	// Tiered is true when the published rate depends on the prompt length of
	// each request (Haiku 5.5: higher above 100K). modelUsage aggregates
	// requests, so the recomputation uses the base tier and is a lower bound.
	Tiered bool
}

// Prices is the list-price table, keyed by canonical model id.
var Prices = map[string]ModelPrice{
	"claude-fable-5-2":  {Input: 8, Output: 40, CacheWrite5m: 10, CacheWrite1h: 16, CacheRead: 0.20},
	"claude-mythos-5-2": {Input: 8, Output: 40, CacheWrite5m: 10, CacheWrite1h: 16, CacheRead: 0.20},
	"claude-opus-5-5":   {Input: 4, Output: 20, CacheWrite5m: 5, CacheWrite1h: 8, CacheRead: 0.20},
	"claude-sonnet-5-5": {Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.10},
	"claude-haiku-5-5":  {Input: 0.10, Output: 0.50, CacheWrite5m: 0.125, CacheWrite1h: 0.20, CacheRead: 0.01, Tiered: true},
}

// Check bases. Only BasisRecomputed and BasisLowerBound carry a dollar value.
const (
	BasisRecomputed   = "recomputed"             // every model priced, every token class known
	BasisLowerBound   = "recomputed-lower-bound" // a tiered model was priced at its base tier
	BasisProviderOnly = "provider-estimate-only" // Codex: no token breakdown exists
	BasisNoBreakdown  = "no-model-usage"         // Claude result without modelUsage
	BasisUnpriced     = "unpriced-model"         // a model missing from the table
	BasisNoTTLSplit   = "no-cache-ttl-split"     // cache writes without the 5m/1h split
	BasisWebSearch    = "web-search-unpriced"    // server tool requests have no table rate
	BasisFastMode     = "fast-mode-unpriced"     // usage.speed=fast changes the rate
	BasisNotList      = "cost-basis-not-list"    // the client did not value at list price
	BasisInvalid      = "invalid-report"         // the report could not be read for a check
)

// SpendCheck is the independent valuation of one provider report.
type SpendCheck struct {
	USD     *float64 `json:"check_usd"`
	Basis   string   `json:"check_basis"`
	Version string   `json:"price_version"`
	Model   string   `json:"model,omitempty"` // the first model that made the check impossible
}

type modelUsage struct {
	CanonicalModel string   `json:"canonicalModel"`
	Input          *float64 `json:"inputTokens"`
	Output         *float64 `json:"outputTokens"`
	CacheRead      *float64 `json:"cacheReadInputTokens"`
	CacheCreate    *float64 `json:"cacheCreationInputTokens"`
	CacheCreate5m  *float64 `json:"cacheCreationEphemeral5mInputTokens"`
	CacheCreate1h  *float64 `json:"cacheCreationEphemeral1hInputTokens"`
	WebSearch      *float64 `json:"webSearchRequests"`
	CostBasis      string   `json:"costBasis"`
}

// CheckReport values a native report independently of the dollars it states.
// It never reads anything but the report.
func CheckReport(provider string, raw []byte) SpendCheck {
	out := SpendCheck{Version: PriceVersion}
	if provider != "claude" {
		out.Basis = BasisProviderOnly
		return out
	}
	var doc struct {
		Usage struct {
			Speed string `json:"speed"`
		} `json:"usage"`
		ModelUsage map[string]modelUsage `json:"modelUsage"`
	}
	if len(raw) > MaxReportBytes || json.NewDecoder(bytes.NewReader(raw)).Decode(&doc) != nil {
		out.Basis = BasisInvalid
		return out
	}
	if len(doc.ModelUsage) == 0 {
		out.Basis = BasisNoBreakdown
		return out
	}
	if doc.Usage.Speed == "fast" {
		out.Basis = BasisFastMode
		return out
	}
	total, basis := 0.0, BasisRecomputed
	for key, u := range doc.ModelUsage {
		name := u.CanonicalModel
		if name == "" {
			name = key
		}
		fail := func(b string) SpendCheck {
			return SpendCheck{Basis: b, Version: PriceVersion, Model: name}
		}
		if u.CostBasis != "" && u.CostBasis != "list" {
			return fail(BasisNotList)
		}
		p, ok := Prices[name]
		if !ok {
			return fail(BasisUnpriced)
		}
		if n(u.WebSearch) > 0 {
			return fail(BasisWebSearch)
		}
		if !count(u.Input) || !count(u.Output) || !count(u.CacheRead) || !count(u.CacheCreate) ||
			!count(u.WebSearch) || !count(u.CacheCreate5m) || !count(u.CacheCreate1h) {
			return fail(BasisInvalid)
		}
		w5, w1 := n(u.CacheCreate5m), n(u.CacheCreate1h)
		if n(u.CacheCreate) > 0 && (u.CacheCreate5m == nil || u.CacheCreate1h == nil || math.Abs(w5+w1-n(u.CacheCreate)) > 0.5) {
			return fail(BasisNoTTLSplit)
		}
		total += (n(u.Input)*p.Input + n(u.Output)*p.Output + n(u.CacheRead)*p.CacheRead +
			w5*p.CacheWrite5m + w1*p.CacheWrite1h) / 1e6
		if p.Tiered {
			basis = BasisLowerBound
		}
	}
	if !validMoney(total) {
		out.Basis = BasisInvalid
		return out
	}
	out.USD, out.Basis = &total, basis
	return out
}

func n(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

// count accepts an absent field or a finite non-negative whole number.
func count(v *float64) bool {
	return v == nil || (*v >= 0 && !math.IsInf(*v, 0) && *v == math.Trunc(*v))
}

// Reconcile verdicts for one reading.
const (
	VerdictWithin    = "within"
	VerdictOutside   = "outside"
	VerdictBelow     = "below-lower-bound" // reported less than a lower-bound check: outside
	VerdictUnchecked = "unchecked"
)

// Compare classifies a reported value against its check. A lower-bound check
// passes any report at or above it (within tolerance below) and fails one below.
// delta is (reported-check)/check, nil when either value is unknown or the
// check is zero.
func Compare(reported *float64, c SpendCheck) (verdict string, delta *float64) {
	if reported == nil || c.USD == nil {
		return VerdictUnchecked, nil
	}
	r, k := *reported, *c.USD
	if k > 0 {
		d := (r - k) / k
		delta = &d
	}
	if math.Abs(r-k) <= reconcileAbsFloor {
		return VerdictWithin, delta
	}
	if c.Basis == BasisLowerBound {
		if r >= k*(1-ReconcileTolerance) {
			return VerdictWithin, delta
		}
		return VerdictBelow, delta
	}
	if k > 0 && math.Abs(r-k) <= ReconcileTolerance*k {
		return VerdictWithin, delta
	}
	return VerdictOutside, delta
}
