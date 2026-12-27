package api

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Priority preemption, behind FCP_PREEMPT=1
// (Server.Preempt, default off). After a queue-pass attempt misses, a queued
// request that lost only on seats may stop ONE running job that is
//   - kind job and preemptible,
//   - on a host the request was refused on for seats alone,
//   - at a priority at least PreemptPriorityGap below the request's,
//   - running for at least PreemptExemption,
//   - not a gang member, and never stopped before.
// The stop goes through the confirmed-termination ladder: only a host's
// CONFIRMED read settles the job, which then ends PREEMPTED (ledger preempted)
// and is requeued as a new QUEUED placement (request.requeue_of). An unproven
// stop settles nothing and that job is not tried again. A request preempts one
// victim at a time (queue.preempting), and a pass starts at most PreemptMax
// preemptions; nothing here runs while HALT or the partition brake holds.

const reasonPreemptCap = "preempt cap reached"

func (s *Server) preemptMax() int {
	if s.PreemptMax > 0 {
		return s.PreemptMax
	}
	return 1
}

// preemptable reports whether v may be preempted for req, which missed on seats
// on the hosts in seatHosts.
func preemptable(v, req model.Placement, seatHosts map[string]bool, now time.Time) bool {
	switch {
	case v.PlacementID == req.PlacementID, v.State != model.PlRunning, v.Kind != agent.KindJob:
		return false
	case v.Request.Preemptible == nil || !*v.Request.Preemptible:
		return false
	case !seatHosts[v.Hid], v.Request.Gang != "", v.Stop != nil:
		return false
	case v.Request.Priority > req.Request.Priority-model.PreemptPriorityGap:
		return false
	case v.StartedAt == nil || now.Sub(*v.StartedAt) < model.PreemptExemption:
		return false
	}
	return true
}

// pickVictim is the preemptable placement with the lowest priority, then the
// latest start (the least work lost), then the smallest id.
func pickVictim(running []model.Placement, req model.Placement, seatHosts, taken map[string]bool, now time.Time) *model.Placement {
	var vs []model.Placement
	for _, v := range running {
		if !taken[v.PlacementID] && preemptable(v, req, seatHosts, now) {
			vs = append(vs, v)
		}
	}
	if len(vs) == 0 {
		return nil
	}
	sort.Slice(vs, func(i, j int) bool {
		a, b := vs[i], vs[j]
		if a.Request.Priority != b.Request.Priority {
			return a.Request.Priority < b.Request.Priority
		}
		if !a.StartedAt.Equal(*b.StartedAt) {
			return a.StartedAt.After(*b.StartedAt)
		}
		return a.PlacementID < b.PlacementID
	})
	return &vs[0]
}

// seatOnlyHosts are the hosts the decision refused for seats alone. Cause names
// only the FIRST failing check (place.EligibleLimited), and the pressure and
// session-cap checks run after the seat check, so a host is seats-only when
// seats is its cause AND its only reason: freeing a seat on a host that is also
// under pressure would stop a job and still not admit the request.
func seatOnlyHosts(dec model.Decision) map[string]bool {
	out := map[string]bool{}
	for _, c := range dec.Candidates {
		if !c.Eligible && c.Cause == "seats" && len(c.Reasons) == 1 {
			out[c.Hid] = true
		}
	}
	return out
}

// maybePreempt runs after a missed queue attempt on placement id. budget is
// the preemptions this pass may still start; taken holds victims already
// chosen in this pass.
func (s *Server) maybePreempt(ctx context.Context, qs QueueStore, id string, now time.Time, budget *int, taken map[string]bool) {
	p, err := s.Store.Placement(ctx, id)
	if err != nil || p.State != model.PlQueued || p.Queue == nil {
		return
	}
	seatHosts := seatOnlyHosts(p.Decision)
	if len(seatHosts) == 0 {
		return
	}
	ss, ok := s.stopStore()
	if !ok {
		return
	}
	ladder, ok := s.stopLauncher()
	if !ok {
		return
	}

	var victim *model.Placement
	if vid := p.Queue.Preempting; vid != "" {
		cur, err := s.Store.Placement(ctx, vid)
		if err == nil && cur.State == model.PlRunning {
			if cur.Stop == nil {
				victim = &cur // recorded but the stop never began: begin it now
			} else if cur.Stop.InFlight(now) {
				return // wait for that stop
			}
			// else: that stop ended unproven; the job keeps running and is
			// never tried again (preemptable refuses a placement with a stop).
		} else if err == nil && !isTerminalPlacement(cur.State) {
			return // LAUNCHING or START_UNKNOWN: not this pass
		}
	}
	if victim == nil {
		running, err := s.Store.Placements(ctx, []string{model.PlRunning}, 500)
		if err != nil {
			s.logf("preempt %s: list running: %v", id, err)
			return
		}
		victim = pickVictim(running, p, seatHosts, taken, now)
	}
	if victim == nil {
		return
	}
	if *budget <= 0 {
		s.logf("preempt %s: %s (%d per pass); job %s left running", id, reasonPreemptCap, s.preemptMax(), victim.PlacementID)
		return
	}
	*budget--
	taken[victim.PlacementID] = true

	grace := time.Duration(model.PreemptGraceS) * time.Second
	if p.Queue.Preempting != victim.PlacementID {
		q := *p.Queue
		q.Preempting = victim.PlacementID
		q.LastReason = "preempting " + victim.PlacementID
		if deadline := now.UTC().Add(grace + stopCtxExtra); q.NextAttemptAt.After(deadline) {
			q.NextAttemptAt = deadline // retry as soon as the stop can have settled
		}
		if err := qs.UpdateQueue(ctx, id, p.Queue.Attempts, q, nil); err != nil {
			s.logf("preempt %s: record victim %s: %v", id, victim.PlacementID, err)
			return
		}
	}
	host, err := s.Store.Host(ctx, victim.Hid)
	if err != nil {
		s.logf("preempt %s: host %s: %v", id, victim.Hid, err)
		return
	}
	reason := fmt.Sprintf("preempted by %s (priority %d over %d)", id, p.Request.Priority, victim.Request.Priority)
	sb := model.StopBlock{
		State: model.StopRequested, GraceS: model.PreemptGraceS, Reason: reason, RequestedBy: "controller/preempt",
		RequestedAt: now.UTC(), DeadlineAt: now.UTC().Add(grace + stopCtxExtra),
		Steps:       []model.StopStep{{Step: model.StopRequested, At: now.UTC(), Detail: stopRequestedDetail(reason)}},
		PreemptedBy: id,
	}
	if err := ss.BeginStop(ctx, victim.PlacementID, sb, now); err != nil {
		s.logf("preempt %s: begin stop of %s: %v", id, victim.PlacementID, err)
		return
	}
	s.logf("preempt: %s (priority %d) stops job %s (priority %d) on %s", id, p.Request.Priority, victim.PlacementID, victim.Request.Priority, victim.Hid)
	s.stopWG.Add(1)
	go s.runStop(context.WithoutCancel(ctx), ladder, ss, *victim, host, sb)
}

func isTerminalPlacement(state string) bool {
	switch state {
	case model.PlExited, model.PlFailed, model.PlPreempted, model.PlCancelled:
		return true
	}
	return false
}

// requeuePreempted records the job a confirmed preemption ended as a new
// QUEUED placement with the same request (requeue_of names the old one; a job
// that had no max_wait_s gets PreemptRequeueWait). Its first attempt waits
// queueBackoffBase so the preempting request is tried first; that request is
// nudged to be due now.
func (s *Server) requeuePreempted(ctx context.Context, victim model.Placement, by string) {
	qs, ok := s.queueStore()
	if !ok {
		s.logf("preempt: requeue of %s skipped: store has no queue", victim.PlacementID)
		return
	}
	now := s.now()
	req := victim.Request
	req.RequeueOf = victim.PlacementID
	req.NotBefore = nil
	if req.MaxWaitS == 0 {
		req.MaxWaitS = model.PreemptRequeueWait
	}
	q := newQueueBlock(req, now)
	q.Attempts = 0
	q.NextAttemptAt = now.UTC().Add(queueBackoffBase)
	q.LastReason = "requeued after preemption by " + by
	id := NewPlacementID(now, s.rnd())
	np := model.Placement{
		PlacementID: id, Kind: victim.Kind, Request: req, State: model.PlQueued, CreatedAt: now, Queue: q,
		Decision: model.Decision{At: now, Candidates: []model.Candidate{}, Reason: q.LastReason},
	}
	if err := s.Store.CreatePlacement(ctx, np); err != nil {
		s.logf("preempt: requeue of %s: %v", victim.PlacementID, err)
		return
	}
	s.logf("preempt: job %s requeued as %s", victim.PlacementID, id)
	if r, err := s.Store.Placement(ctx, by); err == nil && r.State == model.PlQueued && r.Queue != nil && r.Queue.NextAttemptAt.After(now) {
		rq := *r.Queue
		rq.NextAttemptAt = now.UTC()
		if err := qs.UpdateQueue(ctx, by, r.Queue.Attempts, rq, nil); err != nil {
			s.logf("preempt: nudge %s: %v", by, err)
		}
	}
}
