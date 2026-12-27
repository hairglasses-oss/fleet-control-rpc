package api

import (
	"slices"
	"sync"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// rejections is the process-local fleet_placement_rejections_total counter.
// Its zero value is ready to use.
type rejections struct {
	mu sync.Mutex
	n  map[string]int64
}

func (r *rejections) add(class string) {
	if !slices.Contains(accounting.RejectionClasses, class) {
		class = "other"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n == nil {
		r.n = map[string]int64{}
	}
	r.n[class]++
}

func (r *rejections) snapshot() map[string]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]int64, len(r.n))
	for k, v := range r.n {
		out[k] = v
	}
	return out
}

// countDecision adds one rejection per ineligible candidate, under the class
// of its first failing check. Dry runs count too: they take the same decision.
func (s *Server) countDecision(dec model.Decision) {
	for _, c := range dec.Candidates {
		if !c.Eligible {
			s.rej.add(c.Cause)
		}
	}
}
