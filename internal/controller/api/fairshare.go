package api

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// HolderUsager is implemented by a Store that can list seat occupancy per
// holder. Optional: without it the queue pass orders by age alone.
type HolderUsager interface {
	HolderRuns(ctx context.Context, since time.Time) ([]model.HolderRun, error)
}

// SchemaFairShare is GET /v1/fairshare's document schema.
const SchemaFairShare = "fleet.fairshare.v1"

// fairShareUsage returns each holder's decayed seat-hours at now, and
// ok=false when fair share is off (QueueAgeOnly), the store cannot answer, or
// the read fails (logged): the queue pass then orders by age alone.
func (s *Server) fairShareUsage(ctx context.Context, now time.Time) (map[string]float64, bool) {
	if s.QueueAgeOnly {
		return nil, false
	}
	hu, ok := s.Store.(HolderUsager)
	if !ok {
		return nil, false
	}
	runs, err := hu.HolderRuns(ctx, now.Add(-model.FairShareWindow))
	if err != nil {
		s.logf("queue pass: fair share read: %v; ordering by age", err)
		return nil, false
	}
	return model.DecayedSeatHours(runs, now), true
}

// sortQueueCandidates orders one pass's candidates: by FairShareScore of the
// holder's usage and the request's effective age when usage is known, then
// by effective age, enqueued_at and placement id (the order without fair
// share).
func sortQueueCandidates(cands []model.Placement, usage map[string]float64, fair bool, now time.Time) {
	sort.SliceStable(cands, func(i, j int) bool {
		ai, aj := effectiveAge(*cands[i].Queue, now), effectiveAge(*cands[j].Queue, now)
		if fair {
			si := model.FairShareScore(usage[cands[i].Request.Holder], ai)
			sj := model.FairShareScore(usage[cands[j].Request.Holder], aj)
			if si != sj {
				return si < sj
			}
		}
		if ai != aj {
			return ai > aj
		}
		if !cands[i].Queue.EnqueuedAt.Equal(cands[j].Queue.EnqueuedAt) {
			return cands[i].Queue.EnqueuedAt.Before(cands[j].Queue.EnqueuedAt)
		}
		return cands[i].PlacementID < cands[j].PlacementID
	})
}

type fairShareHolder struct {
	Holder    string  `json:"holder"`
	SeatHours float64 `json:"seat_hours"`
}

type fairShareDoc struct {
	Schema           string            `json:"schema"`
	GeneratedAt      time.Time         `json:"generated_at"`
	Enabled          bool              `json:"enabled"`
	HalfLifeH        float64           `json:"half_life_h"`
	WindowH          float64           `json:"window_h"`
	AgeBonusPerHour  float64           `json:"age_bonus_per_hour"`
	AgeBonusCapHours float64           `json:"age_bonus_cap_seat_hours"`
	Holders          []fairShareHolder `json:"holders"`
	Note             string            `json:"note"`
}

const fairShareNote = "seat_hours are each holder's placements' seat occupancy decayed by the half-life; " +
	"the queue pass tries the lowest seat_hours minus the capped wait-age bonus first; " +
	"lock_repo lines stay FIFO and only their head competes"

// handleFairShare answers GET /v1/fairshare: every holder with decayed usage
// in the window, heaviest first. It reads only.
func (s *Server) handleFairShare(w http.ResponseWriter, r *http.Request) {
	if bad := unknownParam(r); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	now := s.now()
	doc := fairShareDoc{
		Schema: SchemaFairShare, GeneratedAt: now.UTC(), Enabled: !s.QueueAgeOnly,
		HalfLifeH: model.FairShareHalfLife.Hours(), WindowH: model.FairShareWindow.Hours(),
		AgeBonusPerHour: model.FairShareAgeBonusPerHour, AgeBonusCapHours: model.FairShareAgeBonusCap,
		Holders: []fairShareHolder{}, Note: fairShareNote,
	}
	hu, ok := s.Store.(HolderUsager)
	if !ok {
		writeErr(w, http.StatusServiceUnavailable, "store keeps no holder usage")
		return
	}
	runs, err := hu.HolderRuns(r.Context(), now.Add(-model.FairShareWindow))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	for h, v := range model.DecayedSeatHours(runs, now) {
		doc.Holders = append(doc.Holders, fairShareHolder{Holder: h, SeatHours: v})
	}
	sort.Slice(doc.Holders, func(i, j int) bool {
		if doc.Holders[i].SeatHours != doc.Holders[j].SeatHours {
			return doc.Holders[i].SeatHours > doc.Holders[j].SeatHours
		}
		return doc.Holders[i].Holder < doc.Holders[j].Holder
	})
	writeJSON(w, http.StatusOK, doc)
}
