// Package accounting projects provider-owned reports without reading credentials,
// transcripts or account balances, and preserves unknown dollar readings.
package accounting

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"regexp"
	"time"
)

const MaxReportBytes = 1 << 20

var identity = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// Binding is explicit request affinity, not an account-admission decision.
// One provider session belongs to one placement; the store enforces uniqueness.
type Binding struct {
	Provider    string `json:"provider"` // claude | codex-1 | codex-2
	AccountSlot string `json:"account_slot"`
	SessionID   string `json:"session_id"`
}

func (b Binding) Validate() error {
	if !identity.MatchString(b.SessionID) || !identity.MatchString(b.AccountSlot) {
		return errors.New("invalid spend identity")
	}
	switch b.Provider {
	case "claude":
	case "codex-1":
		if b.AccountSlot != "codex-acct-01" {
			return errors.New("codex-1 slot mismatch")
		}
	case "codex-2":
		if b.AccountSlot != "codex-acct-02" {
			return errors.New("codex-2 slot mismatch")
		}
	default:
		return errors.New("unknown spend provider")
	}
	return nil
}

// Report is a native provider result plus its authenticated host's explicit
// affinity. Native JSON is decoded transiently; only the safe projection persists.
// Claude results are invocation totals: bind one invocation per placement.
// Codex is a thread lifetime estimate: bind a fresh exclusive thread per placement.
type Report struct {
	Final bool `json:"final"` // producer confirms this is the completed invocation/thread total
	Binding
	PlacementID string          `json:"placement_id"`
	ObservedAt  time.Time       `json:"observed_at"`
	Native      json.RawMessage `json:"native"`
}
type Reading struct {
	USD    *float64
	Source string
	// Identified is true only when the report itself carried the bound native
	// identity (Claude result session_id, Codex threadUsage.threadId). A report
	// with no identity can still project as an unknown reading; a collector must
	// not treat it as the bound session's report.
	Identified bool
}

// Project reads only providers' own dollar reports. Missing dollars, including
// token-only reports, remain nil; subscription price and quota are never money.
func Project(b Binding, raw []byte) (Reading, error) {
	if err := b.Validate(); err != nil {
		return Reading{}, err
	}
	if len(raw) > MaxReportBytes {
		return Reading{}, errors.New("provider report too large")
	}
	var doc struct {
		Type        string   `json:"type"`
		SessionID   string   `json:"session_id"`
		Total       *float64 `json:"total_cost_usd"`
		ThreadUsage *struct {
			ThreadID string `json:"threadId"`
			Micros   *int64 `json:"estimatedUsageUsdMicros"`
		} `json:"threadUsage"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&doc); err != nil {
		return Reading{}, errors.New("invalid provider report")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return Reading{}, errors.New("extra provider report data")
	}
	out := Reading{}
	if b.Provider == "claude" {
		if doc.Type != "result" || doc.SessionID != b.SessionID {
			return out, errors.New("Claude result session mismatch")
		}
		out.USD, out.Source, out.Identified = doc.Total, "claude.result.total_cost_usd", true
	} else {
		out.Source = "codex.account/usage/read.estimatedUsageUsdMicros"
		if doc.ThreadUsage != nil {
			if doc.ThreadUsage.ThreadID != b.SessionID {
				return out, errors.New("Codex usage thread mismatch")
			}
			out.Identified = true
			if doc.ThreadUsage.Micros != nil {
				if *doc.ThreadUsage.Micros < 0 || *doc.ThreadUsage.Micros > 1<<53 {
					return out, errors.New("invalid provider dollar micros")
				}
				usd := float64(*doc.ThreadUsage.Micros) / 1e6
				out.USD = &usd
			}
		}
	}
	if out.USD != nil && !validMoney(*out.USD) {
		return Reading{}, errors.New("invalid provider dollars")
	}
	return out, nil
}
func validMoney(v float64) bool { return v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }

// Total is unknown unless every input is known and coherent. Zero is a reading,
// never a fallback. End may be an observation time for a running cost sample.
func Total(rate, spend *float64, start, end *time.Time) *float64 {
	if rate == nil || spend == nil || start == nil || end == nil || end.Before(*start) || !validMoney(*rate) || !validMoney(*spend) {
		return nil
	}
	total := end.Sub(*start).Hours()**rate + *spend
	if !validMoney(total) {
		return nil
	}
	return &total
}
