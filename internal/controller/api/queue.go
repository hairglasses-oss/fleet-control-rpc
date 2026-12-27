package api

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Queued admission. A POST /v1/run that sends
// max_wait_s does not fail on a transient miss: the placement stays QUEUED with
// an empty decision.chosen (so it holds no seat and no lock:repo) and the
// queue pass retries it through the same admission path handleRun uses.

// QueueStore is the optional Store capability queued admission needs. A Store
// without it answers a request that sends max_wait_s with 501 before anything
// is recorded.
type QueueStore interface {
	// UpdateQueue rewrites the queue block (and the decision when dec is
	// non-nil) of a QUEUED placement, only while its attempts equal
	// wantAttempts: the claim that keeps two passes from launching one row.
	UpdateQueue(ctx context.Context, id string, wantAttempts int, q model.QueueBlock, dec *model.Decision) error
	// EndQueued ends a QUEUED placement FAILED or CANCELLED with the queue's
	// reason; ErrBadState when it is no longer QUEUED.
	EndQueued(ctx context.Context, id, state, reason string, now time.Time) error
}

const (
	maxWaitMaxS = 86400 // upper bound of max_wait_s

	queueBackoffBase = 60 * time.Second
	queueBackoffMax  = time.Hour
	// queueClaimHold is how long a claimed attempt keeps a row off the next
	// pass. A crash mid-attempt makes the row due again after it.
	queueClaimHold = 5 * time.Minute
	// queueAgingPerAttempt is added to a waiting request's age per attempt it
	// has already lost, so a request that keeps missing (a large class) is not
	// starved by small ones that fit first.
	queueAgingPerAttempt = 30 * time.Second

	defaultQueueRetryCap = 30
	defaultQueuePassMax  = 50

	reasonQueueTimeout  = "queue_timeout"
	reasonQueueRetryCap = "queue_retry_cap"
	reasonQueueCanceled = "cancelled"
)

// queueBackoff is the wait after the attempts-th attempt missed:
// min(3600 s, 60 s * 2^(attempts-1)), less a deterministic jitter of up to
// 10% derived from the placement id and attempt number (no random source, so
// a test is stable and the delay never exceeds the sequence value).
func queueBackoff(id string, attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	base := queueBackoffMax
	if attempts-1 < 7 { // 60 * 2^6 = 3840 > 3600: the cap binds from attempt 7
		if b := queueBackoffBase << (attempts - 1); b < base {
			base = b
		}
	}
	h := fnv.New32a()
	fmt.Fprintf(h, "%s/%d", id, attempts)
	sec := int64(base / time.Second)
	jitter := int64(h.Sum32()) % (sec/10 + 1)
	return time.Duration(sec-jitter) * time.Second
}

// transientMiss reports whether a decision with no chosen host is one that
// waiting can change. A miss is permanent only when every host considered is
// structurally ineligible (excluded by policy, or not an agent-host): then no
// state change on those hosts will ever admit the request. Anything else (a
// host not active, unverified, stale, missing a class or seat, saturated, or
// no host enrolled at all) is transient.
func transientMiss(dec model.Decision) bool {
	if len(dec.Candidates) == 0 {
		return true
	}
	for _, c := range dec.Candidates {
		if c.Eligible || (c.Cause != "excluded" && c.Cause != "tag") {
			return true
		}
	}
	return false
}

func (s *Server) queueStore() (QueueStore, bool) {
	q, ok := s.Store.(QueueStore)
	return q, ok
}

func (s *Server) retryCap() int {
	if s.QueueRetryCap > 0 {
		return s.QueueRetryCap
	}
	return defaultQueueRetryCap
}

func (s *Server) passMax() int {
	if s.QueuePassMax > 0 {
		return s.QueuePassMax
	}
	return defaultQueuePassMax
}

// validateQueueFields checks max_wait_s and not_before. A body with neither is
// untouched. The returned status is 0 when the fields are fine.
func (s *Server) validateQueueFields(req model.Request, now time.Time) (int, string) {
	if req.MaxWaitS == 0 && req.NotBefore == nil {
		return 0, ""
	}
	switch {
	case req.MaxWaitS < 0 || req.MaxWaitS > maxWaitMaxS:
		return http.StatusBadRequest, fmt.Sprintf("max_wait_s must be 1..%d", maxWaitMaxS)
	case req.MaxWaitS == 0:
		return http.StatusBadRequest, "not_before requires max_wait_s"
	case req.DryRun:
		return http.StatusBadRequest, "dry_run cannot be queued"
	case req.NotBefore != nil && req.NotBefore.After(now.Add(time.Duration(req.MaxWaitS)*time.Second)):
		return http.StatusBadRequest, "not_before is later than max_wait_s allows"
	}
	if _, ok := s.queueStore(); !ok {
		return http.StatusNotImplemented, "queued admission is not available on this store"
	}
	return 0, ""
}

// newQueueBlock is the block of a request enqueued at now. The first attempt
// (the one inside POST /v1/run) counts, so attempts starts at 1 and the row is
// held off the pass for queueClaimHold while that attempt is in flight.
func newQueueBlock(req model.Request, now time.Time) *model.QueueBlock {
	return &model.QueueBlock{
		EnqueuedAt: now.UTC(), Deadline: now.UTC().Add(time.Duration(req.MaxWaitS) * time.Second),
		NotBefore: req.NotBefore, Attempts: 1, NextAttemptAt: now.UTC().Add(queueClaimHold),
	}
}

// unplaced is dec with no chosen host, so the row holds no lock:repo.
func unplaced(dec model.Decision, reason string) model.Decision {
	dec.Chosen = ""
	if reason != "" {
		dec.Reason = reason
	}
	return dec
}

// requeue records a transient miss of an attempt on a queued placement: the
// decision is stored unplaced, attempts stay as claimed and next_attempt_at is
// now plus the backoff. At the retry cap the placement ends FAILED instead.
func (s *Server) requeue(ctx context.Context, p *model.Placement, reason string, now time.Time) outcome {
	qs, _ := s.queueStore()
	q := *p.Queue
	q.LastReason = reason
	dec := unplaced(p.Decision, reason)
	if q.Attempts >= s.retryCap() {
		return s.endQueued(ctx, p, model.PlFailed, reasonQueueRetryCap, now)
	}
	q.NextAttemptAt = now.UTC().Add(queueBackoff(p.PlacementID, q.Attempts))
	if err := qs.UpdateQueue(ctx, p.PlacementID, p.Queue.Attempts, q, &dec); err != nil {
		s.logf("queue %s: record miss: %v", p.PlacementID, err)
		return outcome{code: http.StatusConflict, reason: "placement is no longer queued", lost: true}
	}
	p.Queue, p.Decision = &q, dec
	return outcome{code: http.StatusAccepted, reason: reason, queued: true}
}

// endQueued ends a queued placement FAILED (queue_timeout, queue_retry_cap) or
// CANCELLED and writes its ledger row. FAILED is the end for a request that
// never found a seat, as an immediate miss ends it today; CANCELLED is kept for
// a caller who withdrew the request.
func (s *Server) endQueued(ctx context.Context, p *model.Placement, state, reason string, now time.Time) outcome {
	qs, _ := s.queueStore()
	if err := qs.EndQueued(ctx, p.PlacementID, state, reason, now); err != nil {
		s.logf("queue %s: end %s: %v", p.PlacementID, reason, err)
		return outcome{code: http.StatusConflict, reason: "placement is no longer queued", lost: true}
	}
	p.State = state
	if p.Queue != nil {
		q := *p.Queue
		q.EndedReason = reason
		p.Queue = &q
	}
	s.writeLedger(ctx, p.PlacementID, nil, p, now)
	return outcome{code: http.StatusConflict, reason: reason}
}

// queuedAhead names a request already waiting on lock:repo:<repo> that a new
// queueable request must queue behind, "" when none. A request whose
// not_before has not come is not ahead yet.
func (s *Server) queuedAhead(ctx context.Context, repo string, now time.Time) string {
	rows, err := s.Store.Placements(ctx, []string{model.PlQueued}, 1000)
	if err != nil {
		s.logf("queue: list for lock %s: %v", repo, err)
		return ""
	}
	for _, p := range rows {
		if p.Queue == nil || p.Request.LockRepo != repo || !p.Queue.Deadline.After(now) {
			continue
		}
		if p.Queue.NotBefore != nil && p.Queue.NotBefore.After(now) {
			continue
		}
		return "lock:repo:" + repo + " has queued request " + p.PlacementID + " ahead"
	}
	return ""
}

// effectiveAge orders waiting requests of different locks: age since enqueue
// plus queueAgingPerAttempt for each attempt already made.
func effectiveAge(q model.QueueBlock, now time.Time) time.Duration {
	return now.Sub(q.EnqueuedAt) + time.Duration(q.Attempts)*queueAgingPerAttempt
}

// QueuePassStats is what one pass did.
type QueuePassStats struct {
	Considered int // QUEUED placements with a queue block
	TimedOut   int // ended queue_timeout
	Attempted  int // claimed and run through admission
	Launched   int // attempts that reached RUNNING, LAUNCHING failures included in Attempted only
	Preempted  int // preemption stops this pass began (0 unless Server.Preempt)
	Halted     bool
	// Braked is true when the mass-partition brake held every attempt:
	// more than half of the heartbeating agent hosts were silent, so a miss
	// would burn a retry against hosts that may only look gone.
	Braked bool
}

// QueueTick is the controller tick hook: it starts one queue pass in its own
// goroutine and returns at once, and does nothing while a pass is in flight, so
// a slow launcher never delays Ticker.Once (lease expiry).
func (s *Server) QueueTick(ctx context.Context) {
	if !s.flag() {
		return
	}
	if _, ok := s.queueStore(); !ok {
		return
	}
	if !s.queueRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.queueRunning.Store(false)
		st := s.RunQueuePass(ctx)
		if st.TimedOut+st.Attempted > 0 {
			s.logf("queue pass: considered=%d timed_out=%d attempted=%d launched=%d", st.Considered, st.TimedOut, st.Attempted, st.Launched)
		}
	}()
}

// RunQueuePass is one scheduler pass. It ends placements past their deadline
// (even while HALT is raised: their wait still runs), and unless HALT is
// raised claims each due placement and runs it through the same admission
// path POST /v1/run uses.
//
// Order: requests naming the same lock_repo are tried strictly FIFO by
// enqueued_at, and only the head of each lock's line is tried in a pass (a
// later request never jumps an earlier one, even when the earlier one is in
// backoff). Across locks and unlocked requests the lowest decayed fair-share
// score goes first (fairshare.go: the holder's decayed seat-hours minus a
// capped wait-age bonus), then the oldest effective age (effectiveAge). At
// most passMax attempts run per pass.
func (s *Server) RunQueuePass(ctx context.Context) QueuePassStats {
	var st QueuePassStats
	qs, ok := s.queueStore()
	if !ok {
		return st
	}
	now := s.now()
	rows, err := s.Store.Placements(ctx, []string{model.PlQueued}, 1000)
	if err != nil {
		s.logf("queue pass: list: %v", err)
		return st
	}
	var waiting []model.Placement
	for _, p := range rows {
		if p.Queue == nil || p.State != model.PlQueued {
			continue
		}
		st.Considered++
		inFlight := p.Decision.Chosen != "" && p.Queue.NextAttemptAt.After(now)
		if !p.Queue.Deadline.After(now) && !inFlight {
			p := p
			if o := s.endQueued(ctx, &p, model.PlFailed, reasonQueueTimeout, now); !o.lost {
				st.TimedOut++
				s.finishAttempt(ctx, p.PlacementID, p)
			}
			continue
		}
		waiting = append(waiting, p)
	}
	if why := s.haltRefusal(ctx, now); why != "" {
		st.Halted = true
		return st
	}
	if s.partitionBraked(ctx, now) {
		st.Braked = true
		return st
	}

	var cands []model.Placement
	lockLines := map[string][]model.Placement{}
	for _, p := range waiting {
		if p.Queue.NotBefore != nil && p.Queue.NotBefore.After(now) {
			continue
		}
		if p.Request.LockRepo != "" {
			lockLines[p.Request.LockRepo] = append(lockLines[p.Request.LockRepo], p)
			continue
		}
		if !p.Queue.NextAttemptAt.After(now) {
			cands = append(cands, p)
		}
	}
	for _, l := range lockLines {
		sort.Slice(l, func(i, j int) bool {
			if !l[i].Queue.EnqueuedAt.Equal(l[j].Queue.EnqueuedAt) {
				return l[i].Queue.EnqueuedAt.Before(l[j].Queue.EnqueuedAt)
			}
			return l[i].PlacementID < l[j].PlacementID
		})
		if h := l[0]; !h.Queue.NextAttemptAt.After(now) {
			cands = append(cands, h)
		}
	}
	usage, fair := s.fairShareUsage(ctx, now)
	sortQueueCandidates(cands, usage, fair, now)
	if len(cands) > s.passMax() {
		cands = cands[:s.passMax()]
	}
	budget, taken := s.preemptMax(), map[string]bool{}
	for _, p := range cands {
		if ctx.Err() != nil {
			break
		}
		launched, tried := s.attemptQueued(ctx, qs, p, now)
		if tried {
			st.Attempted++
		}
		if launched {
			st.Launched++
		}
		if s.Preempt && tried && !launched {
			before := budget
			s.maybePreempt(ctx, qs, p.PlacementID, now, &budget, taken)
			st.Preempted += before - budget
		}
	}
	return st
}

// partitionBraked reports whether the mass-partition brake holds the queue
// pass, and logs each change. A host read that fails holds it too: when
// liveness cannot be judged, no retry is spent.
func (s *Server) partitionBraked(ctx context.Context, now time.Time) bool {
	snaps, err := s.Store.Snapshots(ctx)
	var b model.PartitionBrake
	if err != nil {
		b = model.PartitionBrake{Engaged: true, Reason: "hosts_unreadable"}
	} else {
		hosts := make([]model.Host, 0, len(snaps))
		for _, sn := range snaps {
			hosts = append(hosts, sn.Host)
		}
		b = model.PartitionBrakeOf(hosts, now)
	}
	if was := s.brakeOn.Swap(b.Engaged); was != b.Engaged {
		if b.Engaged {
			s.logf("partition brake ENGAGED: %d of %d agent hosts silent (%s); queue attempts paused", b.Silent, b.Considered, b.Reason)
		} else {
			s.logf("partition brake released: %d of %d agent hosts silent; queue attempts resume", b.Silent, b.Considered)
		}
	}
	return b.Engaged
}

// attemptQueued claims one due placement and runs it through admission. tried
// is false when another pass (or a cancel) got the row first.
func (s *Server) attemptQueued(ctx context.Context, qs QueueStore, p model.Placement, now time.Time) (launched, tried bool) {
	// Claim: attempts+1 and a hold on next_attempt_at, and the decision cleared
	// of any stale chosen host, in one guarded write.
	q := *p.Queue
	q.Attempts++
	q.NextAttemptAt = now.UTC().Add(queueClaimHold)
	dec := unplaced(p.Decision, "")
	if err := qs.UpdateQueue(ctx, p.PlacementID, p.Queue.Attempts, q, &dec); err != nil {
		if !errors.Is(err, model.ErrConflict) && !errors.Is(err, model.ErrBadState) && !errors.Is(err, model.ErrNotFound) {
			s.logf("queue %s: claim: %v", p.PlacementID, err)
		}
		return false, false
	}
	p.Queue, p.Decision = &q, dec
	node := p.Request.Holder
	if i := strings.IndexByte(node, '/'); i >= 0 {
		node = node[:i]
	}
	req := p.Request
	_, snaps, err := s.decideAndRecord(ctx, &req, node, now, func(d model.Decision) error {
		p.Decision = d
		return qs.UpdateQueue(ctx, p.PlacementID, q.Attempts, q, &d)
	})
	if err != nil {
		if !errors.Is(err, model.ErrConflict) && !errors.Is(err, model.ErrBadState) {
			s.logf("queue %s: decide: %v", p.PlacementID, err)
		}
		return false, true
	}
	p.Request = req
	a := &attempt{ctx: ctx, p: p, snaps: snaps, now: now}
	o := s.runAttempt(a)
	if o.lost || o.queued {
		return false, true
	}
	s.finishAttempt(ctx, p.PlacementID, a.p)
	return a.p.State == model.PlRunning, true
}

// handleCancelPlacement is DELETE /v1/placements/{id}: it ends a QUEUED
// placement CANCELLED. Any other state answers 409 naming the state. The
// caller needs the same tag as POST /v1/run and must be the node that placed
// the request (the node part of its holder) or tag:svc.
func (s *Server) handleCancelPlacement(w http.ResponseWriter, r *http.Request) {
	node, _ := NodeFrom(r.Context())
	if !node.HasTag("tag:"+model.TagAgentHost) && !node.HasTag("tag:"+model.TagSvc) {
		writeErr(w, http.StatusForbidden, "node "+node.Name+" may not cancel work (needs tag:"+model.TagAgentHost+" or tag:"+model.TagSvc+")")
		return
	}
	if _, ok := s.queueStore(); !ok {
		writeErr(w, http.StatusNotImplemented, "queued admission is not available on this store")
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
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
	if p.State != model.PlQueued || p.Queue == nil {
		why := "placement " + id + " is " + p.State + "; only QUEUED can be cancelled"
		if p.State == model.PlQueued {
			why = "placement " + id + " is QUEUED but was not queued by max_wait_s; it cannot be cancelled"
		}
		writeErr(w, http.StatusConflict, why)
		return
	}
	now := s.now()
	o := s.endQueued(ctx, &p, model.PlCancelled, reasonQueueCanceled, now)
	if o.lost {
		cur, err := s.Store.Placement(ctx, id)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		writeErr(w, http.StatusConflict, "placement "+id+" is "+cur.State+"; only QUEUED can be cancelled")
		return
	}
	final := s.finishAttempt(ctx, id, p)
	writeJSON(w, http.StatusOK, placementView(final, "", nil, ""))
}
