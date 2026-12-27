package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Session deadline. A RUNNING agent placement
// has a soft deadline (model.Placement.SessionDeadline); its holder renews it
// with POST /v1/placements/{id}/renew. With SessionDeadline on, a tick pass
// stops an overdue session through the ordinary stop ladder (stop.go); off,
// the deadline is only shown on the placement and counted on /metrics.

// DeadlineStore is the optional Store capability renewals need; a Store
// without it answers 501.
type DeadlineStore interface {
	// RenewDeadline sets deadline_at to at when at is later than after and
	// than any stored deadline; ErrBadState for anything but a RUNNING agent,
	// ErrConflict when at would not extend it.
	RenewDeadline(ctx context.Context, id string, at, after time.Time) error
	// BeginDeadlineStop records a deadline stop's REQUESTED block only if,
	// re-read in the same transaction, the placement is still a RUNNING agent
	// past its deadline with no stop block; ErrConflict otherwise.
	BeginDeadlineStop(ctx context.Context, id string, sb model.StopBlock, now time.Time) error
}

// deadlineListMax bounds the RUNNING rows the pass and the gauge read.
const deadlineListMax = 500

// deadlineStops counts fleet_session_deadline_stops_total by
// model.SessionDeadlineOutcomes since the controller started.
type deadlineStops struct {
	mu sync.Mutex
	n  map[string]int64
}

func (d *deadlineStops) add(outcome string, n int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.n == nil {
		d.n = map[string]int64{}
	}
	d.n[outcome] += n
}

func (d *deadlineStops) snapshot() map[string]int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]int64, len(d.n))
	for k, v := range d.n {
		out[k] = v
	}
	return out
}

type renewRequest struct {
	ForS *int `json:"for_s"`
}

// parseRenewBody reads {"for_s": N}: required, MinRenewS..MaxRenewS.
func parseRenewBody(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "body too large")
		} else {
			writeErr(w, http.StatusBadRequest, "bad body")
		}
		return 0, false
	}
	var req renewRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || req.ForS == nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf(`bad json (want {"for_s": %d..%d})`, model.MinRenewS, model.MaxRenewS))
		return 0, false
	}
	if *req.ForS < model.MinRenewS || *req.ForS > model.MaxRenewS {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("for_s must be %d..%d", model.MinRenewS, model.MaxRenewS))
		return 0, false
	}
	return time.Duration(*req.ForS) * time.Second, true
}

// renewLimit is the latest deadline p may be renewed to and why: the scope's
// hard ceiling minus SessionDeadlineMargin, or an open maintenance window on
// p's host starting earlier, minus the same margin.
func (s *Server) renewLimit(ctx context.Context, p model.Placement, now time.Time) (time.Time, string, error) {
	limit := p.ScopeCeiling().Add(-model.SessionDeadlineMargin)
	why := fmt.Sprintf("the scope's hard ceiling %s (RuntimeMaxSec from its launch) less %s", p.ScopeCeiling().Format(time.RFC3339), model.SessionDeadlineMargin)
	mt, ok := s.Store.(Maintainer)
	if !ok {
		return limit, why, nil
	}
	ws, err := mt.OpenMaintenance(ctx)
	if err != nil {
		return time.Time{}, "", err
	}
	for _, m := range ws {
		if m.Hid != p.Hid || m.Over(now) {
			continue
		}
		if at := m.Start.Add(-model.SessionDeadlineMargin); at.Before(limit) {
			limit = at
			why = fmt.Sprintf("maintenance window %s on %s starting %s, less %s", m.ID, m.Hid, m.Start.UTC().Format(time.RFC3339), model.SessionDeadlineMargin)
		}
	}
	return limit, why, nil
}

// handleRenewPlacement is POST /v1/placements/{id}/renew {"for_s": N}: move a
// RUNNING agent's soft deadline to now + N, capped by renewLimit. The caller
// needs the same tag and ownership as POST /v1/placements/{id}/stop. 200 with
// the placement and its deadline block (capped names the cap that applied);
// 409 when the placement has no soft deadline or the cap leaves no room.
func (s *Server) handleRenewPlacement(w http.ResponseWriter, r *http.Request) {
	node, _ := NodeFrom(r.Context())
	if !node.HasTag("tag:"+model.TagAgentHost) && !node.HasTag("tag:"+model.TagSvc) {
		writeErr(w, http.StatusForbidden, "node "+node.Name+" may not renew work (needs tag:"+model.TagAgentHost+" or tag:"+model.TagSvc+")")
		return
	}
	ds, ok := s.Store.(DeadlineStore)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "renewing a session deadline is not available on this store")
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	forD, ok := parseRenewBody(w, r)
	if !ok {
		return
	}
	p, err := s.Store.Placement(ctx, id)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	owner := p.Request.Holder
	if i := strings.IndexByte(owner, '/'); i >= 0 {
		owner = owner[:i]
	}
	if !node.HasTag("tag:"+model.TagSvc) && !strings.EqualFold(owner, node.Name) {
		writeErr(w, http.StatusForbidden, "node "+node.Name+" did not place "+id)
		return
	}
	now := s.now()
	cur, has := p.SessionDeadline()
	switch {
	case p.Kind != agent.KindAgent:
		writeErr(w, http.StatusConflict, "placement "+id+" is a "+p.Kind+"; only an agent session has a soft deadline (a job's ceiling is max_runtime_s)")
		return
	case p.State != model.PlRunning || !has:
		writeErr(w, http.StatusConflict, "placement "+id+" is "+p.State+"; only a RUNNING agent can be renewed")
		return
	case p.Stop != nil:
		writeErr(w, http.StatusConflict, "placement "+id+" carries a stop ("+p.Stop.State+"); a session being stopped, or whose stop is unresolved, cannot be renewed")
		return
	}
	want := now.UTC().Add(forD)
	limit, why, err := s.renewLimit(ctx, p, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	capped := ""
	if want.After(limit) {
		want, capped = limit, why
	}
	if !want.After(cur) {
		msg := fmt.Sprintf("placement %s deadline %s cannot be extended", id, cur.Format(time.RFC3339))
		if !limit.After(cur) {
			msg += ": no room under " + why
		} else {
			msg += fmt.Sprintf(": now + for_s is not later (at most %s)", limit.Format(time.RFC3339))
		}
		writeErr(w, http.StatusConflict, msg)
		return
	}
	if err := ds.RenewDeadline(ctx, id, want, cur); err != nil {
		if errors.Is(err, model.ErrConflict) || errors.Is(err, model.ErrBadState) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		s.storeErr(w, err)
		return
	}
	s.logf("renew %s: deadline %s -> %s by %s%s", id, cur.Format(time.RFC3339), want.Format(time.RFC3339), node.Name, cappedNote(capped))
	got, err := s.Store.Placement(ctx, id)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	b := placementView(got, "", nil, s.aliasFor(ctx, got.Hid, nil))
	b.Deadline = got.Deadline(now, s.SessionDeadline)
	writeJSON(w, http.StatusOK, renewBody{placementBody: b, Capped: capped})
}

type renewBody struct {
	placementBody
	// Capped names the limit that shortened the renewal; absent when the
	// full for_s was granted.
	Capped string `json:"capped,omitempty"`
}

func cappedNote(c string) string {
	if c == "" {
		return ""
	}
	return " (capped by " + c + ")"
}

// pastDeadline counts RUNNING agents past their soft deadline, for
// fleet_sessions_past_deadline.
func (s *Server) pastDeadline(ctx context.Context, now time.Time) (int, error) {
	running, err := s.Store.Placements(ctx, []string{model.PlRunning}, deadlineListMax)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range running {
		if p.PastDeadline(now) {
			n++
		}
	}
	return n, nil
}

func (s *Server) deadlineMax() int {
	if s.SessionDeadlineMax > 0 {
		return s.SessionDeadlineMax
	}
	return model.SessionDeadlineStopMax
}

// SessionDeadlineTick is the controller tick hook for session deadlines. It
// does nothing unless SessionDeadline is on; then it starts one pass at a
// time on its own goroutine, so a slow store never delays lease expiry.
func (s *Server) SessionDeadlineTick(ctx context.Context) {
	if !s.SessionDeadline || !s.deadlineRunning.CompareAndSwap(false, true) {
		return
	}
	// The pass goroutine is itself counted on stopWG, so the stops it adds
	// never race a WaitStops that sees a zero counter.
	s.stopWG.Add(1)
	go func() {
		defer s.stopWG.Done()
		defer s.deadlineRunning.Store(false)
		s.deadlinePass(ctx)
	}()
}

// deadlinePass stops RUNNING agents past their soft deadline. At most
// deadlineMax deadline stops are in flight at once, across passes: the
// budget of a pass is the cap less the deadline stops still in flight. Each
// stop is recorded by BeginDeadlineStop, which re-checks the row in its own
// transaction, so a renewal or an operator stop that lands after the list
// wins and the placement is skipped. A placement that already carries a stop
// block is left alone: a stop in flight is waited on, and one that ended
// unproven is never retried by the controller (it stays counted as past
// deadline, so the alert shows it). Hitting the cap is logged with the count
// left running.
func (s *Server) deadlinePass(ctx context.Context) {
	ss, ok := s.stopStore()
	if !ok {
		return
	}
	ds, ok := s.Store.(DeadlineStore)
	if !ok {
		return
	}
	ladder, ok := s.stopLauncher()
	if !ok {
		return
	}
	now := s.now()
	running, err := s.Store.Placements(ctx, []string{model.PlRunning}, deadlineListMax)
	if err != nil {
		s.logf("session deadline: list running: %v", err)
		return
	}
	if len(running) >= deadlineListMax {
		s.logf("session deadline: listed the %d-row limit of RUNNING placements; overdue sessions beyond it are not seen this pass", deadlineListMax)
	}
	budget := s.deadlineMax()
	for _, p := range running {
		if p.Stop != nil && p.Stop.RequestedBy == model.SessionDeadlineRequester && p.Stop.InFlight(now) {
			budget--
		}
	}
	var capped int64
	for _, p := range running {
		at, has := p.SessionDeadline()
		if !has || now.Before(at) || p.Stop != nil || p.Hid == "" {
			continue
		}
		if budget <= 0 {
			capped++
			continue
		}
		host, err := s.Store.Host(ctx, p.Hid)
		if err != nil {
			s.logf("session deadline: %s: host %s: %v", p.PlacementID, p.Hid, err)
			s.dlStops.add("error", 1)
			continue
		}
		grace := time.Duration(model.SessionDeadlineGraceS) * time.Second
		reason := "session deadline " + at.Format(time.RFC3339) + " passed"
		sb := model.StopBlock{
			State: model.StopRequested, GraceS: model.SessionDeadlineGraceS, Reason: reason, RequestedBy: model.SessionDeadlineRequester,
			RequestedAt: now.UTC(), DeadlineAt: now.UTC().Add(grace + stopCtxExtra),
			Steps: []model.StopStep{{Step: model.StopRequested, At: now.UTC(), Detail: stopRequestedDetail(reason)}},
		}
		if err := ds.BeginDeadlineStop(ctx, p.PlacementID, sb, now); err != nil {
			if errors.Is(err, model.ErrConflict) || errors.Is(err, model.ErrNotFound) {
				s.logf("session deadline: %s: skipped, changed since listed: %v", p.PlacementID, err)
				continue
			}
			s.logf("session deadline: %s: begin stop: %v", p.PlacementID, err)
			s.dlStops.add("error", 1)
			continue
		}
		budget--
		s.dlStops.add("begun", 1)
		s.logf("session deadline: stopping agent %s on %s (deadline %s, holder %s)", p.PlacementID, p.Hid, at.Format(time.RFC3339), p.Request.Holder)
		s.stopWG.Add(1)
		go s.runStop(context.WithoutCancel(ctx), ladder, ss, p, host, sb)
	}
	if capped > 0 {
		s.dlStops.add("capped", capped)
		s.logf("session deadline: CAP REACHED: %d deadline stops in flight at most; %d overdue session(s) left running until a later pass", s.deadlineMax(), capped)
	}
}
