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
	"time"
	"unicode"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Stopping a placement. POST
// /v1/placements/{id}/stop starts the confirmed-termination ladder on the
// placement's host and answers 202 at once; the ladder runs on a goroutine of
// its own and its outcome is read from the placement's stop block. Only a read
// of "populated 0" on the host settles the placement (CANCELLED, reason
// stopped, seat and lock released through the ordinary end path); an unproven
// stop settles nothing.
//
// Nothing in this package calls the handler or the ladder on its own: no tick,
// drain, quota or preemption path stops a placement. Only an explicit request
// from the placement's holder node or tag:svc does.

// StopStore is the optional Store capability the stop endpoint needs. A Store
// without it answers 501.
type StopStore interface {
	// BeginStop records the REQUESTED block; ErrBadState when the placement is
	// not stoppable, ErrConflict when a stop is in flight.
	BeginStop(ctx context.Context, id string, sb model.StopBlock, now time.Time) error
	// UpdateStop rewrites the block of the same stop (equal requested_at);
	// ErrConflict when it was superseded.
	UpdateStop(ctx context.Context, id string, sb model.StopBlock) error
}

const (
	stopGraceDefaultS = 60
	stopGraceMinS     = 5
	stopGraceMaxS     = 600
	// stopCtxExtra is added to the grace to bound the whole ladder, ssh included.
	stopCtxExtra     = 60 * time.Second
	stopReasonMax    = 200
	stopRecordBudget = 15 * time.Second // the final writes outlive a cancelled ladder context
	reasonStopped    = "stopped"
)

func (s *Server) stopStore() (StopStore, bool) {
	q, ok := s.Store.(StopStore)
	return q, ok
}

func (s *Server) stopLauncher() (model.StopLadderLauncher, bool) {
	l, ok := s.Launcher.(model.StopLadderLauncher)
	return l, ok
}

// WaitStops blocks until every running stop ladder has finished. A stop that is
// cut off by process exit leaves its block in flight until its deadline passes
// (model.StopBlock.InFlight), after which a new request may take it over.
func (s *Server) WaitStops() { s.stopWG.Wait() }

type stopRequest struct {
	GraceS *int   `json:"grace_s"`
	Reason string `json:"reason"`
}

// parseStopBody reads the optional body. An absent or empty body is the
// defaults; an unknown field, a grace outside 5..600 or a reason over 200
// characters is a 400 message.
func parseStopBody(w http.ResponseWriter, r *http.Request) (grace int, reason string, ok bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "body too large")
		} else {
			writeErr(w, http.StatusBadRequest, "bad body")
		}
		return 0, "", false
	}
	grace = stopGraceDefaultS
	if len(bytes.TrimSpace(raw)) == 0 {
		return grace, "", true
	}
	var req stopRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeErr(w, http.StatusBadRequest, `bad json (want {"grace_s": 5..600, "reason": "..."})`)
		return 0, "", false
	}
	if req.GraceS != nil {
		grace = *req.GraceS
	}
	if grace < stopGraceMinS || grace > stopGraceMaxS {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("grace_s must be %d..%d", stopGraceMinS, stopGraceMaxS))
		return 0, "", false
	}
	reason = strings.TrimSpace(req.Reason)
	if len([]rune(reason)) > stopReasonMax {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("reason must be at most %d characters", stopReasonMax))
		return 0, "", false
	}
	for _, c := range reason {
		if unicode.IsControl(c) {
			writeErr(w, http.StatusBadRequest, "reason must not contain control characters")
			return 0, "", false
		}
	}
	return grace, reason, true
}

// handleStopPlacement is POST /v1/placements/{id}/stop. The caller needs the
// same tag as POST /v1/run and must be the node that placed the request (the
// node part of its holder) or tag:svc, exactly as DELETE /v1/placements/{id}.
func (s *Server) handleStopPlacement(w http.ResponseWriter, r *http.Request) {
	node, _ := NodeFrom(r.Context())
	if !node.HasTag("tag:"+model.TagAgentHost) && !node.HasTag("tag:"+model.TagSvc) {
		writeErr(w, http.StatusForbidden, "node "+node.Name+" may not stop work (needs tag:"+model.TagAgentHost+" or tag:"+model.TagSvc+")")
		return
	}
	ss, ok := s.stopStore()
	if !ok {
		writeErr(w, http.StatusNotImplemented, "stopping a placement is not available on this store")
		return
	}
	ladder, ok := s.stopLauncher()
	if !ok {
		writeErr(w, http.StatusNotImplemented, "stopping a placement is not available on this launcher")
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	graceS, reason, ok := parseStopBody(w, r)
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
	if why := notStoppable(p, now); why != "" {
		writeErr(w, http.StatusConflict, why)
		return
	}
	host, err := s.Store.Host(ctx, p.Hid)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	grace := time.Duration(graceS) * time.Second
	sb := model.StopBlock{
		State: model.StopRequested, GraceS: graceS, Reason: reason, RequestedBy: node.Name,
		RequestedAt: now.UTC(), DeadlineAt: now.UTC().Add(grace + stopCtxExtra),
		Steps: []model.StopStep{{Step: model.StopRequested, At: now.UTC(), Detail: stopRequestedDetail(reason)}},
	}
	if err := ss.BeginStop(ctx, id, sb, now); err != nil {
		if errors.Is(err, model.ErrConflict) || errors.Is(err, model.ErrBadState) {
			cur, rerr := s.Store.Placement(ctx, id)
			if rerr != nil {
				s.storeErr(w, rerr)
				return
			}
			why := notStoppable(cur, s.now())
			if why == "" {
				why = "placement " + id + " cannot be stopped now"
			}
			writeErr(w, http.StatusConflict, why)
			return
		}
		s.storeErr(w, err)
		return
	}
	s.stopWG.Add(1)
	go s.runStop(context.WithoutCancel(ctx), ladder, ss, p, host, sb)

	p.Stop = &sb
	writeJSON(w, http.StatusAccepted, placementView(p, "", nil, hostAlias(host)))
}

func stopRequestedDetail(reason string) string {
	if reason == "" {
		return "stop requested"
	}
	return "stop requested: " + reason
}

// notStoppable names why p cannot take a stop at now, "" when it can.
func notStoppable(p model.Placement, now time.Time) string {
	id := p.PlacementID
	switch p.State {
	case model.PlQueued:
		return "placement " + id + " is QUEUED; it holds no host, use DELETE /v1/placements/" + id + " to cancel it"
	case model.PlExited, model.PlFailed, model.PlPreempted, model.PlCancelled:
		return "placement " + id + " is " + p.State + "; only a LAUNCHING, RUNNING or START_UNKNOWN placement can be stopped"
	case model.PlLaunching, model.PlRunning, model.PlStartUnknown:
		if p.Hid == "" {
			return "placement " + id + " is " + p.State + " but has no host"
		}
	default:
		return "placement " + id + " is " + p.State + "; only a LAUNCHING, RUNNING or START_UNKNOWN placement can be stopped"
	}
	if p.Stop != nil && p.Stop.InFlight(now) {
		return "placement " + id + " already has a stop in flight (" + p.Stop.State + ")"
	}
	return ""
}

// runStop is the ladder, off the request goroutine. It is bounded by the grace
// plus stopCtxExtra and survives the request ending. Its last act is always one
// write of the final block (CONFIRMED or UNKNOWN).
func (s *Server) runStop(parent context.Context, ladder model.StopLadderLauncher, ss StopStore, p model.Placement, host model.Host, sb model.StopBlock) {
	defer s.stopWG.Done()
	id := p.PlacementID
	ctx, cancel := context.WithTimeout(parent, time.Duration(sb.GraceS)*time.Second+stopCtxExtra)
	defer cancel()

	final := func(state, detail string, steps []model.StopStep, mode string) {
		at := s.now().UTC()
		out := sb
		out.State, out.Mode = state, mode
		out.EndedAt = &at
		out.Steps = append(append([]model.StopStep{}, sb.Steps...), steps...)
		out.Steps = append(out.Steps, model.StopStep{Step: state, At: at, Detail: detail})
		wctx, wcancel := context.WithTimeout(context.WithoutCancel(parent), stopRecordBudget)
		defer wcancel()
		if err := ss.UpdateStop(wctx, id, out); err != nil {
			s.logf("stop %s: record %s: %v", id, state, err)
		}
		fp := p
		if got, err := s.Store.Placement(wctx, id); err == nil {
			fp = got
		}
		if state == model.StopConfirmed && s.Evidence != nil {
			s.Evidence(fp)
		}
	}

	rep, err := ladder.StopLadder(ctx, host, p.Kind, id, time.Duration(sb.GraceS)*time.Second)
	if err != nil {
		s.logf("stop %s: ladder on %s: %v", id, host.Hid, err)
		final(model.StopUnknown, "outcome unknown, nothing settled: "+err.Error(), nil, "")
		return
	}
	var steps []model.StopStep
	for _, st := range rep.Result.Steps {
		if st.Step == agent.StopConfirmed || st.Step == agent.StopUnknown {
			continue // the controller writes the terminal step itself
		}
		steps = append(steps, model.StopStep{Step: st.Step, At: st.At, Detail: st.Detail})
	}
	if rep.Result.Verdict != agent.StopConfirmed {
		final(model.StopUnknown, "not proven: "+rep.Result.Reason+"; placement keeps its state and seat", steps, rep.Mode)
		return
	}

	// A v1 agent proves a stop from a units read, which sees scopes and not
	// escaped pids. A START_UNKNOWN placement is START_UNKNOWN precisely because
	// its panes may sit outside the slice (cgroup-escape), so that proof
	// cannot free its seat.
	if rep.Mode == model.StopModeV1Fallback && s.startUnknown(parent, id, p) {
		steps = append(steps, model.StopStep{Step: agent.StopPanes, At: s.now().UTC(), Detail: v1EscapedPanesDetail})
		final(model.StopUnknown, v1EscapedPanesDetail+"; placement keeps its state and seat", steps, rep.Mode)
		return
	}

	// CONFIRMED by the host: settle through the ordinary end path.
	sctx, scancel := context.WithTimeout(context.WithoutCancel(parent), stopRecordBudget)
	defer scancel()
	if sb.PreemptedBy != "" {
		// A preemption: end PREEMPTED with the ledger's preempted mark,
		// then requeue the job as a new placement.
		err = s.endPlacementPreempted(sctx, id, sb.PreemptedBy, s.snapshotOf(sctx, p.Hid), &p)
		if err == nil {
			s.requeuePreempted(sctx, p, sb.PreemptedBy)
		}
	} else {
		err = s.endPlacement(sctx, id, reasonStopped, nil, s.snapshotOf(sctx, p.Hid), &p)
	}
	switch {
	case err == nil:
		final(model.StopConfirmed, rep.Result.Reason, steps, rep.Mode)
	case errors.Is(err, model.ErrBadState):
		// The heartbeat noticed the absent unit first and ended the placement.
		cur := "terminal"
		if got, gerr := s.Store.Placement(sctx, id); gerr == nil {
			cur = got.State
		}
		final(model.StopConfirmed, rep.Result.Reason+"; placement was already "+cur, steps, rep.Mode)
	default:
		s.logf("stop %s: release after confirmed stop: %v", id, err)
		final(model.StopUnknown, "host confirmed the stop but the release failed: "+err.Error(), steps, rep.Mode)
	}
}

// v1EscapedPanesDetail is the UNKNOWN reason of a v1-fallback stop on a
// START_UNKNOWN or LAUNCHING placement.
const v1EscapedPanesDetail = "v1 agent cannot see escaped panes"

// panesUnproven reports whether a placement in this state may have panes
// outside its slice that a v1 units read cannot see: START_UNKNOWN (a
// cgroup-escape launch lands there) and LAUNCHING (its launch has not yet
// reported whether the panes stayed inside the slice).
func panesUnproven(state string) bool {
	return state == model.PlStartUnknown || state == model.PlLaunching
}

// startUnknown reports whether the placement is START_UNKNOWN or LAUNCHING
// (panesUnproven), by the row read at request time or by a fresh read now. A
// read that fails counts as yes: an unreadable state must not free a seat.
func (s *Server) startUnknown(parent context.Context, id string, p model.Placement) bool {
	if panesUnproven(p.State) {
		return true
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(parent), stopRecordBudget)
	defer cancel()
	cur, err := s.Store.Placement(rctx, id)
	if err != nil {
		return true
	}
	return panesUnproven(cur.State)
}
