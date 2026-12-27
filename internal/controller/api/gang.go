package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/place"
)

// Gang placement: POST /v1/gang places 2..16 fleet.run.v1 members all
// or nothing. Every member is decided under one hold of lockMu against a copy
// of the snapshots whose seats_free drops as members are placed, and every
// seat is leased in ONE store transaction (GangAcquirer). Workers (members
// 1..n-1) launch first and the orchestrator (member 0) last, so it never runs
// without its workers. A member that does not reach RUNNING stops the gang:
// the members not yet launched are cancelled and their seats released, and
// members already running are left running (preemption stays off).

const (
	MinGangMembers = 2
	MaxGangMembers = 16
	// gangLaunchBudget bounds how long after the seats were leased a member
	// may still be launched: a RESERVED seat's lease is not renewed until its
	// unit runs, so a member launched after the lease TTL could share its slot
	// with a later placement. The margin covers one launch round trip.
	gangLaunchBudget = model.LeaseTTL - 20*time.Second
)

// Gang states in the fleet.gang.v1 reply.
const (
	GangRunning = "RUNNING" // every member is RUNNING
	GangRefused = "REFUSED" // no member was seated; nothing was recorded or launched
	GangFailed  = "FAILED"  // seats were taken but no member is running or may be
	GangPartial = "PARTIAL" // some members run (or may), the rest failed or were cancelled
)

// GangAcquirer is implemented by a Store that can lease several seats in one
// transaction, all or none (store.AcquireGang).
type GangAcquirer interface {
	AcquireGang(ctx context.Context, seats []model.GangSeat, now time.Time) ([]model.Lease, error)
}

type gangBody struct {
	Schema  string    `json:"schema"`
	Members []runBody `json:"members"`
}

// gangRefusal is one member's decision in a REFUSED reply: nothing was
// recorded, so there is no placement to show.
type gangRefusal struct {
	Member   int            `json:"member"`
	Chosen   string         `json:"chosen,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	Decision model.Decision `json:"decision"`
}

type gangReply struct {
	Schema  string          `json:"schema"`
	GangID  string          `json:"gang_id"`
	State   string          `json:"state"`
	Reason  string          `json:"reason,omitempty"`
	Members []placementBody `json:"members"`
	Refused []gangRefusal   `json:"refused,omitempty"`
}

func (s *Server) handleGang(w http.ResponseWriter, r *http.Request) {
	node, _ := NodeFrom(r.Context())
	if !node.HasTag("tag:"+model.TagAgentHost) && !node.HasTag("tag:"+model.TagSvc) {
		writeErr(w, http.StatusForbidden, "node "+node.Name+" may not place work (needs tag:"+model.TagAgentHost+" or tag:"+model.TagSvc+")")
		return
	}
	ga, ok := s.Store.(GangAcquirer)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "store cannot lease a gang in one transaction")
		return
	}
	var body gangBody
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Schema != model.SchemaGang {
		writeErr(w, http.StatusBadRequest, "schema must be "+model.SchemaGang)
		return
	}
	n := len(body.Members)
	if n < MinGangMembers || n > MaxGangMembers {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("a gang has %d..%d members, got %d", MinGangMembers, MaxGangMembers, n))
		return
	}
	reqs := make([]model.Request, n)
	for i, m := range body.Members {
		req, code, msg := validateRun(node.Name, m)
		if code != 0 {
			writeErr(w, code, fmt.Sprintf("member %d: %s", i, msg))
			return
		}
		if req.MaxWaitS != 0 || req.NotBefore != nil || req.DryRun {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("member %d: max_wait_s, not_before and dry_run are refused in a gang", i))
			return
		}
		reqs[i] = req
	}
	if msg := gangSelfConflict(reqs); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}

	now := s.now()
	if why := s.haltRefusal(r.Context(), now); why != "" {
		writeErr(w, http.StatusServiceUnavailable, why)
		return
	}
	// From here every outcome is recorded even if the client goes away.
	ctx := context.WithoutCancel(r.Context())
	gangID := "gang-" + strings.ToLower(NewPlacementID(now, s.rnd()))
	ids := make([]string, n)
	for i := range reqs {
		ids[i] = NewPlacementID(now, s.rnd())
		reqs[i].Gang, reqs[i].GangMember = gangID, i
	}

	ps, snaps, refused, err := s.decideGang(ctx, reqs, ids, node.Name, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if refused != nil {
		writeJSON(w, http.StatusConflict, gangReply{
			Schema: model.SchemaGang, GangID: gangID, State: GangRefused,
			Reason: fmt.Sprintf("member %d: %s", refused[0].Member, refused[0].Reason), Members: []placementBody{}, Refused: refused,
		})
		return
	}

	snapOf := func(hid string) *model.HostSnapshot {
		for i := range snaps {
			if snaps[i].Host.Hid == hid {
				return &snaps[i]
			}
		}
		return nil
	}
	seats := make([]model.GangSeat, n)
	for i, p := range ps {
		seats[i] = model.GangSeat{
			Hid: p.Decision.Chosen, PlacementID: p.PlacementID, Holder: p.Request.Holder,
			Unit: agent.LaunchSpec{Kind: p.Kind, PlacementID: p.PlacementID}.Unit(),
		}
	}
	leases, aerr := ga.AcquireGang(ctx, seats, now)
	if aerr != nil {
		// The transaction rolled back: no member holds a seat. End every row.
		code, reason := http.StatusInternalServerError, "gang acquire failed"
		if errors.Is(aerr, model.ErrNoSeat) {
			code, reason = http.StatusConflict, "no free seat at acquire: "+aerr.Error()
		} else {
			s.logf("gang %s: acquire: %v", gangID, aerr)
		}
		for i := range ps {
			if err := s.endPlacement(ctx, ps[i].PlacementID, "failed", nil, snapOf(ps[i].Decision.Chosen), &ps[i]); err != nil {
				s.logf("gang %s: end member %d: %v", gangID, i, err)
			}
		}
		s.writeGang(ctx, w, code, gangID, GangFailed, reason, ps)
		return
	}

	// Workers first, the orchestrator (member 0) last.
	order := make([]int, 0, n)
	for i := 1; i < n; i++ {
		order = append(order, i)
	}
	order = append(order, 0)
	stopped, reason := -1, ""
	for k, i := range order {
		if stopped < 0 && s.now().Sub(now) > gangLaunchBudget {
			stopped, reason = i, fmt.Sprintf("gang launch passed its %s budget before member %d", gangLaunchBudget, i)
		}
		if stopped >= 0 {
			for _, j := range order[k:] {
				if err := s.endPlacement(ctx, ps[j].PlacementID, "cancelled", nil, snapOf(ps[j].Decision.Chosen), &ps[j]); err != nil {
					s.logf("gang %s: cancel member %d: %v", gangID, j, err)
				}
			}
			break
		}
		a := &attempt{ctx: ctx, p: ps[i], snaps: snaps, snap: snapOf(leases[i].Hid), now: now}
		o := s.launchReserved(a, leases[i])
		ps[i] = a.p
		if a.p.State != model.PlRunning {
			stopped = i
			reason = fmt.Sprintf("member %d did not start (%s): %s", i, a.p.State, o.reason)
		}
	}

	running, unknown := 0, 0
	for _, p := range ps {
		switch p.State {
		case model.PlRunning:
			running++
		case model.PlStartUnknown, model.PlLaunching:
			unknown++
		}
	}
	switch {
	case running == n:
		s.writeGang(ctx, w, http.StatusCreated, gangID, GangRunning, "", ps)
	case running == 0 && unknown == 0:
		s.writeGang(ctx, w, http.StatusUnprocessableEntity, gangID, GangFailed, reason, ps)
	default:
		s.writeGang(ctx, w, http.StatusAccepted, gangID, GangPartial, reason, ps)
	}
}

// gangSelfConflict refuses a gang that would refuse itself: two members on one
// lock_repo, or two members of different holders whose write scopes overlap.
func gangSelfConflict(reqs []model.Request) string {
	locks := map[string]int{}
	var claims []model.ScopeClaim
	for i, req := range reqs {
		if req.LockRepo != "" {
			if j, dup := locks[req.LockRepo]; dup {
				return fmt.Sprintf("members %d and %d both take lock:repo:%s", j, i, req.LockRepo)
			}
			locks[req.LockRepo] = i
		}
		if len(req.Scope) > 0 {
			if c, mine, theirs, hit := model.ScopeConflict(req.Scope, req.Holder, claims); hit {
				return fmt.Sprintf("member %d scope %s overlaps member %s scope %s", i, mine, c.PlacementID, theirs)
			}
			claims = append(claims, model.ScopeClaim{PlacementID: fmt.Sprint(i), Holder: req.Holder, State: model.PlQueued, Scope: req.Scope})
		}
	}
	return ""
}

// decideGang decides every member under one hold of lockMu, each against
// snapshots whose seats_free already counts the members placed before it,
// with the lock:repo, write-scope and marathon checks of decideAndRecord. If
// any member has no host it returns the refusals and records nothing;
// otherwise it records every member's row (QUEUED, with its decision) before
// releasing lockMu, so a concurrent admission sees the gang's locks and scopes.
func (s *Server) decideGang(ctx context.Context, reqs []model.Request, ids []string, callerNode string, now time.Time) ([]model.Placement, []model.HostSnapshot, []gangRefusal, error) {
	snaps, err := s.Store.Snapshots(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	s.fillLiveSessions(ctx, snaps, now)
	if err := s.fillMaintenance(ctx, snaps, now); err != nil {
		return nil, nil, nil, err
	}
	for _, req := range reqs {
		if needsToolCaps(req) {
			if err := s.fillToolCaps(ctx, snaps); err != nil {
				return nil, nil, nil, err
			}
			break
		}
	}
	work := append([]model.HostSnapshot(nil), snaps...)

	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	var claims []model.ScopeClaim
	if sc, ok := s.Store.(ScopeClaimer); ok {
		for _, req := range reqs {
			if len(req.Scope) > 0 {
				if claims, err = sc.ScopeClaims(ctx, now); err != nil {
					return nil, nil, nil, err
				}
				break
			}
		}
	}
	active := -1 // marathons that may hold a seat, read once on first need
	decs := make([]model.Decision, len(reqs))
	var refused []gangRefusal
	for i := range reqs {
		req := &reqs[i]
		if req.PreferHid == "" && req.Profile != "" && place.Profiles[req.Profile].PreferCaller {
			req.PreferHid = callerHid(snaps, callerNode)
		}
		dec := s.Placer.Decide(work, *req, now)
		s.countDecision(dec)
		if rl, ok := s.Store.(RepoLocker); ok && dec.Chosen != "" && req.LockRepo != "" {
			holder, lerr := rl.RepoLockHolder(ctx, req.LockRepo, now)
			if lerr != nil {
				return nil, nil, nil, lerr
			}
			if holder != "" {
				dec.Chosen, dec.Reason = "", "lock:repo:"+req.LockRepo+" held by placement "+holder
				s.rej.add("lock")
			}
		}
		if dec.Chosen != "" && len(req.Scope) > 0 {
			if c, mine, theirs, hit := model.ScopeConflict(req.Scope, req.Holder, claims); hit {
				dec.Chosen = ""
				dec.Reason = "scope " + mine + " overlaps " + theirs + " held by placement " + c.PlacementID + " (holder " + c.Holder + ", " + c.State + ")"
				s.rej.add("scope")
			}
		}
		marathon := req.Profile != "" && place.Profiles[req.Profile].Marathon
		if dec.Chosen != "" && marathon {
			if active < 0 {
				if active, err = s.activeMarathons(ctx); err != nil {
					return nil, nil, nil, err
				}
			}
			if ok, why := place.MarathonAdmits(snaps, active); !ok {
				dec.Chosen, dec.Reason = "", why
				s.rej.add("quota")
			}
		}
		if dec.Chosen != "" {
			for j := range work {
				if work[j].Host.Hid == dec.Chosen {
					work[j].SeatsFree--
				}
			}
			if marathon {
				active++
			}
		} else {
			refused = append(refused, gangRefusal{Member: i, Reason: dec.Reason, Decision: dec})
		}
		decs[i] = dec
	}
	if refused != nil {
		return nil, snaps, refused, nil
	}
	ps := make([]model.Placement, len(reqs))
	for i := range reqs {
		ps[i] = model.Placement{PlacementID: ids[i], Kind: reqs[i].Kind, Request: reqs[i], State: model.PlQueued, Decision: decs[i], CreatedAt: now}
		if err := s.Store.CreatePlacement(ctx, ps[i]); err != nil {
			// End the rows already written so none is stranded QUEUED.
			for j := 0; j < i; j++ {
				if eerr := s.endPlacement(ctx, ids[j], "cancelled", nil, nil, &ps[j]); eerr != nil {
					s.logf("gang: cancel member %d after a failed insert: %v", j, eerr)
				}
			}
			return nil, nil, nil, err
		}
	}
	return ps, snaps, nil, nil
}

// writeGang finishes every member (re-read, Evidence) and answers.
func (s *Server) writeGang(ctx context.Context, w http.ResponseWriter, code int, gangID, state, reason string, ps []model.Placement) {
	out := make([]placementBody, 0, len(ps))
	aliases := map[string]string{}
	for _, p := range ps {
		final := s.finishAttempt(ctx, p.PlacementID, p)
		b := placementView(final, "", nil, s.aliasFor(ctx, final.Hid, aliases))
		b.Deadline = final.Deadline(s.now(), s.SessionDeadline)
		out = append(out, b)
	}
	writeJSON(w, code, gangReply{Schema: model.SchemaGang, GangID: gangID, State: state, Reason: reason, Members: out})
}
