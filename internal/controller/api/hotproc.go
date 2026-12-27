package api

import (
	"context"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// hotProcFreshFor is how long a hotproc reading counts: the same limit as the
// host labels and the other probe-derived facts (model.LabelsFreshFor, three
// probe cycles). Older, the row says stale: true and the reader treats it as
// the last report, not the present.
const hotProcFreshFor = model.LabelsFreshFor

// hotproc states of hotProcView.State. absent means the latest probe report
// carried no hotproc.state (an agent that is not sampling); it is never a count
// of 0.
const (
	hotProcAbsent   = "absent"
	hotProcObserved = model.HotProcObserved
	hotProcError    = model.HotProcError
)

// hotProcView is the host's flagged-process report.
// count, closing_scope_count and top are null unless state is observed (and
// closing_scope_count also when the host could not read it). Observed with
// count 0 has top: []. Top holds at most five entries, so count can exceed it.
type hotProcView struct {
	State             string               `json:"state"`
	Reason            string               `json:"reason,omitempty"`
	Count             *int                 `json:"count"`
	ClosingScopeCount *int                 `json:"closing_scope_count"`
	Top               []model.HotProcEntry `json:"top"`
	TopUnparsed       int                  `json:"top_unparsed,omitempty"`
	// YoungCount and YoungTop are the short window; null unless state is
	// observed and the agent sent hotproc.young_count.
	YoungCount       *int                 `json:"young_count"`
	YoungTop         []model.HotProcEntry `json:"young_top"`
	YoungTopUnparsed int                  `json:"young_top_unparsed,omitempty"`
	ObservedAt       *time.Time           `json:"observed_at"`
	Stale            bool                 `json:"stale"`
}

// hotProcOf renders the stored group. Always non-nil: a host that never
// reported one is absent, not missing.
func hotProcOf(f model.HostFacts, now time.Time) *hotProcView {
	h := f.HotProc
	if h == nil {
		return &hotProcView{State: hotProcAbsent, Reason: "no_hotproc_state"}
	}
	at := h.ObservedAt.UTC()
	v := &hotProcView{
		State: h.State, Reason: h.Reason, ObservedAt: &at, Stale: now.Sub(h.ObservedAt) > hotProcFreshFor,
	}
	if h.State == hotProcObserved && h.Count != nil {
		n := *h.Count
		v.Count = &n
		if h.ClosingScopeCount != nil {
			c := *h.ClosingScopeCount
			v.ClosingScopeCount = &c
		}
		v.Top = append([]model.HotProcEntry{}, h.Top...)
		v.TopUnparsed = h.TopUnparsed
		if h.YoungCount != nil {
			y := *h.YoungCount
			v.YoungCount = &y
			v.YoungTop = append([]model.HotProcEntry{}, h.YoungTop...)
			v.YoungTopUnparsed = h.YoungTopUnparsed
		}
	} else if h.State != hotProcError {
		// A state the store should never hand over: say error, never a count.
		v.State, v.Reason = hotProcError, "invalid_state"
	}
	return v
}

// hotProcFor reads one host's stored facts and renders hotproc; nil when the
// store cannot read host facts at all (then nothing is known, not even absent).
func (s *Server) hotProcFor(ctx context.Context, hid string, now time.Time) (*hotProcView, error) {
	fr, ok := s.Store.(model.HostFactsReader)
	if !ok {
		return nil, nil
	}
	f, err := fr.HostFacts(ctx, hid)
	if err != nil {
		return nil, err
	}
	return hotProcOf(f, now), nil
}
