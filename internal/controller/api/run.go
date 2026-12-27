package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/place"
)

// flexDuration decodes duration_estimate from either an integer (nanoseconds,
// Go's default for time.Duration) or a Go duration string such as "4h".
type flexDuration time.Duration

func (d *flexDuration) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	switch {
	case s == "null":
		return nil
	case strings.HasPrefix(s, `"`):
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		v, err := time.ParseDuration(str)
		if err != nil {
			return errors.New("duration_estimate: not a Go duration")
		}
		*d = flexDuration(v)
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return errors.New("duration_estimate: not an integer")
	}
	*d = flexDuration(n)
	return nil
}

// runBody is model.Request with duration_estimate shadowed by the flexible
// type (the shallower field wins over the embedded one in encoding/json).
type runBody struct {
	model.Request
	DurationEst flexDuration `json:"duration_estimate,omitempty"`
}

// placementBody is the fleet.placement.v1 reply.
type placementBody struct {
	Schema      string              `json:"schema"`
	PlacementID string              `json:"placement_id"`
	Kind        string              `json:"kind"`
	State       string              `json:"state"`
	Reason      string              `json:"reason,omitempty"`
	Hid         string              `json:"hid,omitempty"`
	SlotIndex   *int                `json:"slot_index,omitempty"`
	Unit        string              `json:"unit,omitempty"`
	AttachHint  string              `json:"attach_hint,omitempty"`
	Attach      string              `json:"attach,omitempty"` // full "ssh -t <alias> tmux -L <unit> attach" line
	Request     requestView         `json:"request"`
	Decision    model.Decision      `json:"decision"`
	Launch      *agent.LaunchResult `json:"launch"`
	CreatedAt   time.Time           `json:"created_at"`
	StartedAt   *time.Time          `json:"started_at"`
	// EndedAt and ExitCode are what the store settled (a job's exit receipt, a
	// confirmed stop); absent while nothing has ended. exit_code 0 is shown: the
	// field is a pointer, so omitempty drops only "not recorded".
	EndedAt  *time.Time `json:"ended_at,omitempty"`
	ExitCode *int       `json:"exit_code,omitempty"`
	// EndReason says why it ended:
	// max_runtime (killed at request.max_runtime_s), oom_kill, exited (its own
	// exit code), signal:<SIG>, stopped, preempted, unit_absent ... Absent while
	// running and on rows that ended before the field existed.
	EndReason string `json:"end_reason,omitempty"`
	// Queue is the wait-queue block of a request that sent max_wait_s; absent
	// otherwise, so the reply of any other request is unchanged.
	Queue *queueView `json:"queue,omitempty"`
	// Stop is the stop record of a placement that was sent POST
	// /v1/placements/{id}/stop; absent otherwise.
	Stop *model.StopBlock `json:"stop,omitempty"`
	// Deadline is a started agent's soft session deadline, on GET
	// /v1/placements[/{id}] and the renew reply; absent for a job.
	Deadline *model.DeadlineView `json:"deadline,omitempty"`
	// Gate is a gate job's settled gate block: repo, head and the log
	// path on the placement's host. On GET /v1/placements/{id} once the exit
	// receipt is recorded; absent otherwise.
	Gate *accounting.Gate `json:"gate,omitempty"`
}

// queueView is model.QueueBlock as the reply shows it: next_attempt_at is
// absent once the wait is over.
type queueView struct {
	EnqueuedAt    time.Time  `json:"enqueued_at"`
	Deadline      time.Time  `json:"deadline"`
	NotBefore     *time.Time `json:"not_before,omitempty"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	LastReason    string     `json:"last_reason,omitempty"`
	EndedReason   string     `json:"ended_reason,omitempty"`
}

// requestView is the placement-relevant part of the stored request: what
// the placer was given after profile expansion. cmd, cwd and env are left
// out on purpose (env may carry op:// references, and nothing here echoes a
// request value a client did not need back).
type requestView struct {
	Profile     string            `json:"profile,omitempty"`
	Classes     map[string]string `json:"classes,omitempty"`
	Forbid      map[string]string `json:"forbid,omitempty"`
	Preemptible *bool             `json:"preemptible,omitempty"`
	PreferHid   string            `json:"prefer_hid,omitempty"`
	Gang        string            `json:"gang,omitempty"`        // The gang this placement is a member of
	GangMember  *int              `json:"gang_member,omitempty"` // Its index in the gang (0 = orchestrator)
	Tool        string            `json:"tool,omitempty"`        // The agent CLI (its prompt is not echoed)
}

// placementView builds the reply. alias is the ssh name of the placement's
// host ("" when unknown): attach_hint stays the bare tmux command, which the
// mesh's fleet_run prefixes itself, and attach carries the whole ssh line.
func placementView(p model.Placement, reason string, launch *agent.LaunchResult, alias string) placementBody {
	b := placementBody{
		Schema: model.SchemaPlacement, PlacementID: p.PlacementID, Kind: p.Kind, State: p.State,
		Reason: reason, Hid: p.Hid, SlotIndex: p.SlotIndex, Unit: p.Unit,
		Decision: p.Decision, Launch: p.Launch, CreatedAt: p.CreatedAt, StartedAt: p.StartedAt,
		EndedAt: p.EndedAt, ExitCode: p.ExitCode, EndReason: p.EndReason,
		Request: requestView{
			Profile: p.Request.Profile, Classes: p.Request.Classes, Forbid: p.Request.Forbid,
			Preemptible: p.Request.Preemptible, PreferHid: p.Request.PreferHid,
			Tool: p.Request.Tool,
		},
	}
	if p.Request.Gang != "" {
		m := p.Request.GangMember
		b.Request.Gang, b.Request.GangMember = p.Request.Gang, &m
	}
	if launch != nil {
		b.Launch = launch
	}
	if p.Stop != nil {
		sb := *p.Stop
		b.Stop = &sb
	}
	if p.Queue != nil {
		q := p.Queue
		v := &queueView{
			EnqueuedAt: q.EnqueuedAt, Deadline: q.Deadline, NotBefore: q.NotBefore, Attempts: q.Attempts,
			LastReason: q.LastReason, EndedReason: q.EndedReason,
		}
		if p.State == model.PlQueued { // nothing is scheduled once the wait is over
			next := q.NextAttemptAt
			v.NextAttemptAt = &next
		}
		b.Queue = v
		if b.Reason == "" {
			switch {
			case q.EndedReason != "":
				b.Reason = q.EndedReason
			case p.State == model.PlQueued:
				b.Reason = q.LastReason
			}
		}
	}
	if p.State == model.PlRunning {
		unit := p.Unit
		if unit == "" {
			unit = p.Kind + "-" + p.PlacementID
		}
		b.AttachHint = "tmux -L " + strings.TrimSuffix(unit, ".scope") + " attach"
		if alias != "" {
			b.Attach = "ssh -t " + alias + " " + b.AttachHint
		}
	}
	return b
}

// hostAlias is the name to ssh to for a host: its ssh_alias, else its
// registry name, else its hid.
func hostAlias(h model.Host) string {
	for _, v := range []string{h.SSHAlias, h.RegistryName, h.Hid} {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// aliasFor looks the placement's host up; "" when it has none or the lookup
// fails (the reply then carries attach_hint only).
func (s *Server) aliasFor(ctx context.Context, hid string, cache map[string]string) string {
	if hid == "" {
		return ""
	}
	if a, ok := cache[hid]; ok {
		return a
	}
	a := ""
	if h, err := s.Store.Host(ctx, hid); err == nil {
		a = hostAlias(h)
	}
	if cache != nil {
		cache[hid] = a
	}
	return a
}

// callerHid is the hid of the snapshot whose hid or registry name is the
// caller's whois node name, "" when none is.
func callerHid(snaps []model.HostSnapshot, node string) string {
	for _, sn := range snaps {
		if strings.EqualFold(sn.Host.Hid, node) || strings.EqualFold(sn.Host.RegistryName, node) {
			return sn.Host.Hid
		}
	}
	return ""
}

// seatHoldingStates are the placement states that may hold a host seat.
var seatHoldingStates = []string{model.PlReserved, model.PlLaunching, model.PlRunning, model.PlStartUnknown}

// activeMarathons counts placements with profile marathon that may hold a
// seat. The fleet has at most a few dozen seats, so 500 rows bounds it.
func (s *Server) activeMarathons(ctx context.Context) (int, error) {
	ps, err := s.Store.Placements(ctx, seatHoldingStates, 500)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range ps {
		if p.Request.Profile != "" && place.Profiles[p.Request.Profile].Marathon {
			n++
		}
	}
	return n, nil
}

// memSeatFloor is the smallest memory_max a placement is clamped to (6 GiB,
// host standard: "floor 6 GB, never above 25% of RAM").
const memSeatFloor int64 = 6 << 30

// memClassRAM is the lower bound of each mem class (the probe's bands), the
// only RAM figure the controller holds for a host.
var memClassRAM = map[string]int64{"m": 24 << 30, "l": 48 << 30, "xl": 96 << 30}

// memCap is the largest memory_max a placement on snap may carry: 25% of the
// host's RAM (the lower bound of its mem class), never below memSeatFloor.
// A host with no known mem class is capped at the default seat size.
func memCap(snap *model.HostSnapshot) int64 {
	ram, ok := memClassRAM[snap.Labels["mem"].Value]
	if !ok {
		return max(agent.DefaultMemoryMax, memSeatFloor)
	}
	return max(ram/4, memSeatFloor)
}

// sharedCwd reports whether cwd is under /shared (st.shared, JuiceFS) other
// than /shared/handoff: worktrees and build output never run there.
func sharedCwd(cwd string) bool {
	if strings.TrimSpace(cwd) == "" {
		return false
	}
	c := path.Clean(cwd)
	if c != "/shared" && !strings.HasPrefix(c, "/shared/") {
		return false
	}
	return c != "/shared/handoff" && !strings.HasPrefix(c, "/shared/handoff/")
}

// holderFor replaces the self-asserted host part of holder (before the first
// "/") with the caller's whois node name; the session part is kept.
func holderFor(node, holder string) string {
	holder = strings.TrimSpace(holder)
	if i := strings.IndexByte(holder, '/'); i >= 0 {
		holder = holder[i+1:]
	}
	if holder == "" {
		return node
	}
	return node + "/" + holder
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	// Placing work is an operator action: tag:agent-host or tag:svc only
	// (tag:mobile may read, never place).
	node, _ := NodeFrom(r.Context())
	if !node.HasTag("tag:"+model.TagAgentHost) && !node.HasTag("tag:"+model.TagSvc) {
		writeErr(w, http.StatusForbidden, "node "+node.Name+" may not place work (needs tag:"+model.TagAgentHost+" or tag:"+model.TagSvc+")")
		return
	}
	var body runBody
	if !decodeBody(w, r, &body) {
		return
	}
	req, code, msg := validateRun(node.Name, body)
	if code != 0 {
		writeErr(w, code, msg)
		return
	}
	var dry DryRunLauncher
	if req.DryRun {
		d, ok := s.Launcher.(DryRunLauncher)
		if !ok {
			writeErr(w, http.StatusBadRequest, "launcher does not support dry_run")
			return
		}
		dry = d
	}

	// One clock reading serves the queue validation, the HALT check and the
	// placement.
	now := s.now()
	if code, msg := s.validateQueueFields(req, now); code != 0 {
		writeErr(w, code, msg)
		return
	}
	queueable := req.MaxWaitS > 0
	// A fleet HALT refuses before anything is recorded; a request that
	// opted into queued admission waits it out instead.
	haltWhy := s.haltRefusal(r.Context(), now)
	if haltWhy != "" && !queueable {
		writeErr(w, http.StatusServiceUnavailable, haltWhy)
		return
	}

	// From here the outcome must be recorded even if the client goes away, so
	// a dropped connection never strands a placement in LAUNCHING.
	ctx := context.WithoutCancel(r.Context())
	id := NewPlacementID(now, s.rnd())

	// A queueable request that cannot be tried yet is recorded as waiting
	// without a decision: HALT raised, not_before in the future, or an earlier
	// queued request on the same lock_repo (a later request never jumps it).
	deferred := queueable && req.NotBefore != nil && req.NotBefore.After(now)
	ahead := ""
	if queueable && req.LockRepo != "" && haltWhy == "" && !deferred {
		ahead = s.queuedAhead(ctx, req.LockRepo, now)
	}
	if haltWhy != "" || deferred || ahead != "" {
		reason := haltWhy
		q := newQueueBlock(req, now)
		switch {
		case haltWhy != "":
			q.NextAttemptAt = now.UTC().Add(queueBackoff(id, 1))
		case deferred:
			reason = "not_before " + req.NotBefore.UTC().Format(time.RFC3339)
			q.Attempts, q.NextAttemptAt = 0, req.NotBefore.UTC()
		default:
			reason = ahead
			q.Attempts, q.NextAttemptAt = 0, now.UTC()
		}
		q.LastReason = reason
		p := model.Placement{
			PlacementID: id, Kind: req.Kind, Request: req, State: model.PlQueued, CreatedAt: now, Queue: q,
			Decision: model.Decision{At: now, Candidates: []model.Candidate{}, Reason: reason},
		}
		if err := s.Store.CreatePlacement(ctx, p); err != nil {
			s.storeErr(w, err)
			return
		}
		s.writeRun(ctx, w, p, nil, outcome{code: http.StatusAccepted, reason: reason, queued: true})
		return
	}

	var p model.Placement
	_, snaps, err := s.decideAndRecord(ctx, &req, node.Name, now, func(dec model.Decision) error {
		p = model.Placement{PlacementID: id, Kind: req.Kind, Request: req, State: model.PlQueued, Decision: dec, CreatedAt: now}
		// A request that opted in carries a queue block when a miss can be waited
		// out (or when a host was chosen and a lost seat race may need to be).
		if queueable && (dec.Chosen != "" || transientMiss(dec)) {
			p.Queue = newQueueBlock(req, now)
		}
		return s.Store.CreatePlacement(ctx, p)
	})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	a := &attempt{ctx: ctx, p: p, snaps: snaps, dry: dry, now: now}
	o := s.runAttempt(a)
	s.writeRun(ctx, w, a.p, a.snap, o)
}

// validateRun checks one fleet.run.v1 body, rewrites its holder from the
// caller's whois node name, normalises its scope and expands its profile. It
// is shared by POST /v1/run and every member of POST /v1/gang. A non-zero
// code is the HTTP status to refuse with and msg the reason.
func validateRun(node string, body runBody) (model.Request, int, string) {
	req := body.Request
	req.DurationEst = time.Duration(body.DurationEst)
	switch {
	case req.Schema != model.SchemaRun:
		return req, http.StatusBadRequest, "schema must be " + model.SchemaRun
	case req.Kind != agent.KindAgent && req.Kind != agent.KindJob:
		return req, http.StatusBadRequest, "kind must be agent or job"
	case len(req.Cmd) == 0 && req.Tool == "" && req.Prompt == "":
		return req, http.StatusBadRequest, "cmd is empty (or name a tool)"
	case strings.TrimSpace(req.Holder) == "":
		return req, http.StatusBadRequest, "holder is required"
	case sharedCwd(req.Cwd):
		return req, http.StatusBadRequest, "cwd under /shared is refused (only /shared/handoff); work trees stay on st.local"
	case req.Gang != "" || req.GangMember != 0:
		return req, http.StatusBadRequest, "gang and gang_member are set by the controller (POST /v1/gang), never by a client"
	case req.RequeueOf != "":
		return req, http.StatusBadRequest, "requeue_of is set by the controller when it requeues a preempted job, never by a client"
	case req.Priority < 0 || req.Priority > model.MaxPriority:
		return req, http.StatusBadRequest, fmt.Sprintf("priority must be 0..%d", model.MaxPriority)
	}
	req.Holder = holderFor(node, req.Holder)
	if req.MaxRuntimeS != 0 && (req.Kind != agent.KindJob || req.MaxRuntimeS < model.MinMaxRuntimeS ||
		time.Duration(req.MaxRuntimeS)*time.Second > model.MaintenanceHorizon) {
		return req, http.StatusBadRequest, fmt.Sprintf("max_runtime_s must be %d..%d and only on a job", model.MinMaxRuntimeS, int(model.MaintenanceHorizon/time.Second))
	}
	if req.GateRepo != "" || req.GateHead != "" {
		if req.Kind != agent.KindJob {
			return req, http.StatusBadRequest, "gate_repo and gate_head are for a job only"
		}
		if err := accounting.ValidateGateRequest(req.GateRepo, req.GateHead); err != nil {
			return req, http.StatusBadRequest, err.Error()
		}
		if req.Cwd != "" {
			return req, http.StatusBadRequest, "cwd is set by the gate (the clone at gate_head); leave it empty"
		}
	}
	sc, serr := model.NormalizeScope(req.Scope)
	if serr != nil {
		return req, http.StatusBadRequest, serr.Error()
	}
	req.Scope = sc
	// A profile expands into classes, forbidden classes and preemptible
	// before anything is placed; unknown and refused profiles are 400.
	exp, perr := place.ExpandProfile(req)
	if perr != nil {
		return req, http.StatusBadRequest, perr.Error()
	}
	req = exp
	// A tool builds cmd from its launch profile when cmd is empty, and is a
	// placement constraint either way; a bad tool or prompt is 400.
	texp, terr := place.ExpandTool(req)
	if terr != nil {
		return req, http.StatusBadRequest, terr.Error()
	}
	req = texp
	if req.SpendBinding != nil {
		if err := req.SpendBinding.Validate(); err != nil {
			return req, http.StatusBadRequest, err.Error()
		}
	}
	if err := accounting.ValidateArtifactURL(req.ArtifactURL); err != nil {
		return req, http.StatusBadRequest, err.Error()
	}
	return req, 0, ""
}

// writeRun finishes an attempt (re-read, Evidence) and answers with the
// placement as stored.
func (s *Server) writeRun(ctx context.Context, w http.ResponseWriter, p model.Placement, snap *model.HostSnapshot, o outcome) {
	final := s.finishAttempt(ctx, p.PlacementID, p)
	alias := ""
	if snap != nil {
		alias = hostAlias(snap.Host)
	}
	b := placementView(final, o.reason, o.launch, alias)
	b.Deadline = final.Deadline(s.now(), s.SessionDeadline)
	writeJSON(w, o.code, b)
}

// finishAttempt re-reads the stored placement (falling back to the local
// copy), hands it to Evidence and returns it.
func (s *Server) finishAttempt(ctx context.Context, id string, fallback model.Placement) model.Placement {
	final, err := s.Store.Placement(ctx, id)
	if err != nil {
		s.logf("run %s: re-read placement: %v", id, err)
		final = fallback
	}
	if s.Evidence != nil {
		s.Evidence(final)
	}
	return final
}

// decideAndRecord is the decision half of admission, shared by POST /v1/run
// and the queue pass: snapshots, the placement decision, the lock:repo check
// and the marathon cap. record writes the row that carries the decision
// (CreatePlacement for a new request, a guarded queue update for a queued one)
// while lockMu is still held, so two concurrent admissions on a repo cannot
// both pass the check before either row shows its chosen host.
func (s *Server) decideAndRecord(ctx context.Context, req *model.Request, callerNode string, now time.Time, record func(dec model.Decision) error) (model.Decision, []model.HostSnapshot, error) {
	return s.placementDecision(ctx, req, callerNode, now, "", record)
}

func (s *Server) placementDecision(ctx context.Context, req *model.Request, callerNode string, now time.Time, hid string, record func(model.Decision) error) (model.Decision, []model.HostSnapshot, error) {
	snaps, err := s.Store.Snapshots(ctx)
	if err != nil {
		return model.Decision{}, nil, err
	}
	candidates := snaps
	if hid != "" {
		candidates = nil
		for i := range snaps {
			if snaps[i].Host.Hid == hid {
				candidates = append(candidates, snaps[i])
			}
		}
		if len(candidates) != 1 {
			return model.Decision{At: now, Reason: "requested HID absent or ambiguous"}, snaps, nil
		}
	}
	s.fillLiveSessions(ctx, candidates, now)
	if err := s.fillMaintenance(ctx, candidates, now); err != nil {
		return model.Decision{}, nil, err
	}
	if needsToolCaps(*req) {
		if err := s.fillToolCaps(ctx, candidates); err != nil {
			return model.Decision{}, nil, err
		}
	}
	if req.PreferHid == "" && req.Profile != "" && place.Profiles[req.Profile].PreferCaller {
		req.PreferHid = callerHid(snaps, callerNode)
	}
	dec := s.Placer.Decide(candidates, *req, now)
	if hid != "" && dec.Chosen != "" && dec.Chosen != hid {
		return model.Decision{}, nil, errors.New("placer returned a different HID")
	}
	if record != nil {
		s.countDecision(dec)
	}
	// lock:repo:<name> is serialised: the check and the insert share one
	// mutex so two concurrent gates on a repo cannot both pass.
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if rl, ok := s.Store.(RepoLocker); ok && req.LockRepo != "" {
		holder, lerr := rl.RepoLockHolder(ctx, req.LockRepo, now)
		if lerr != nil {
			return dec, snaps, lerr
		}
		if holder != "" {
			dec.Chosen = ""
			dec.Reason = "lock:repo:" + req.LockRepo + " held by placement " + holder
			if record != nil {
				s.rej.add("lock")
			}
		}
	}
	// A write scope another holder's placement holds refuses the request; the
	// check and the insert share lockMu so two overlapping launches cannot
	// both pass.
	if sc, ok := s.Store.(ScopeClaimer); ok && dec.Chosen != "" && len(req.Scope) > 0 {
		claims, serr := sc.ScopeClaims(ctx, now)
		if serr != nil {
			return dec, snaps, serr
		}
		if c, mine, theirs, hit := model.ScopeConflict(req.Scope, req.Holder, claims); hit {
			dec.Chosen = ""
			dec.Reason = "scope " + mine + " overlaps " + theirs + " held by placement " + c.PlacementID + " (holder " + c.Holder + ", " + c.State + ")"
			if record != nil {
				s.rej.add("scope")
			}
		}
	}
	// The marathon cap counts placements that may hold a seat; the check and
	// the insert share lockMu so two concurrent marathons cannot both pass.
	if dec.Chosen != "" && req.Profile != "" && place.Profiles[req.Profile].Marathon {
		active, merr := s.activeMarathons(ctx)
		if merr != nil {
			return dec, snaps, merr
		}
		if ok, why := place.MarathonAdmits(snaps, active); !ok {
			dec.Chosen = ""
			dec.Reason = why
			if record != nil {
				s.rej.add("quota")
			}
		}
	}
	if record != nil {
		return dec, snaps, record(dec)
	}
	return dec, snaps, nil
}

// attempt is one admission attempt after its decision is recorded: the
// placement as stored (updated as the attempt moves it), the snapshots the
// decision was made on, and the dry-run launcher for a dry_run request.
type attempt struct {
	ctx   context.Context
	p     model.Placement
	snaps []model.HostSnapshot
	snap  *model.HostSnapshot // the chosen host's snapshot, once found
	dry   DryRunLauncher
	now   time.Time // the clock reading the decision and the seat acquire share
}

// outcome is how an attempt ended. code is the HTTP status an immediate run
// answers with; queued says the miss was transient and the placement keeps
// waiting; lost says the row was no longer QUEUED when the attempt tried to
// write it (cancelled, timed out or claimed elsewhere), so nothing ran.
type outcome struct {
	code   int
	reason string
	launch *agent.LaunchResult
	queued bool
	lost   bool
}

// runAttempt is the acquire-and-launch half of admission, shared by POST
// /v1/run and the queue pass. A transient miss on a placement that has a queue
// block keeps it QUEUED (requeue); every other miss, and every launch outcome,
// ends exactly as an immediate run's does.
func (s *Server) runAttempt(a *attempt) outcome {
	ctx := a.ctx
	p := &a.p
	id, req, dec, snaps := p.PlacementID, p.Request, p.Decision, a.snaps
	release := func(reason string) {
		if err := s.endPlacement(ctx, id, reason, nil, a.snap, p); err != nil {
			s.logf("run %s: release %q: %v", id, reason, err)
		}
	}
	fail := func(code int, reason string) outcome {
		release("failed")
		p.State = model.PlFailed
		return outcome{code: code, reason: reason}
	}
	// miss is a failure that waiting can change.
	miss := func(reason string) outcome {
		if p.Queue != nil {
			return s.requeue(ctx, p, reason, s.now())
		}
		return fail(http.StatusConflict, reason)
	}

	if dec.Chosen == "" {
		if p.Queue != nil && transientMiss(dec) {
			return miss(dec.Reason)
		}
		return fail(http.StatusConflict, dec.Reason)
	}
	if a.snap == nil {
		for i := range snaps {
			if snaps[i].Host.Hid == dec.Chosen {
				a.snap = &snaps[i]
				break
			}
		}
	}
	snap := a.snap
	if snap == nil {
		s.logf("run %s: placer chose unknown host %q", id, dec.Chosen)
		return miss("chosen host is not in the snapshot")
	}

	unit := agent.LaunchSpec{Kind: req.Kind, PlacementID: id}.Unit()
	lease, err := s.Store.Acquire(ctx, dec.Chosen, id, req.Holder, unit, a.now)
	if err != nil {
		if errors.Is(err, model.ErrNoSeat) {
			return miss("no free seat at acquire")
		}
		if p.Queue != nil && (errors.Is(err, model.ErrBadState) || errors.Is(err, model.ErrNotFound)) {
			s.logf("run %s: acquire: placement no longer queued: %v", id, err)
			return outcome{code: http.StatusConflict, reason: "placement is no longer queued", lost: true}
		}
		s.logf("run %s: acquire: %v", id, err)
		return fail(http.StatusInternalServerError, "acquire failed")
	}
	return s.launchReserved(a, lease)
}

// launchReserved is the launch half of an attempt whose seat is already held
// by lease (a.snap set to the chosen host's snapshot): LAUNCHING, the launch
// spec, then the launch (or dry run) and its outcome. Shared by runAttempt and
// each member of a gang, whose seats AcquireGang took in one transaction.
func (s *Server) launchReserved(a *attempt, lease model.Lease) outcome {
	ctx := a.ctx
	p := &a.p
	id, req, snap := p.PlacementID, p.Request, a.snap
	release := func(reason string) {
		if err := s.endPlacement(ctx, id, reason, nil, a.snap, p); err != nil {
			s.logf("run %s: release %q: %v", id, reason, err)
		}
	}
	fail := func(code int, reason string) outcome {
		release("failed")
		p.State = model.PlFailed
		return outcome{code: code, reason: reason}
	}
	slot := lease.SlotIndex
	p.Hid, p.SlotIndex, p.Unit, p.State = lease.Hid, &slot, lease.Unit, model.PlReserved

	if err := s.Store.SetPlacementState(ctx, id, model.PlLaunching, s.now(), nil); err != nil {
		s.logf("run %s: set LAUNCHING: %v", id, err)
		return fail(http.StatusInternalServerError, "could not record launch")
	}
	p.State = model.PlLaunching

	spec := agent.LaunchSpec{
		ArtifactURL: req.ArtifactURL, Schema: agent.SchemaLaunch, Kind: req.Kind, PlacementID: id, Cmd: req.Cmd, Cwd: req.Cwd, Env: req.Env,
		SpendBinding: req.SpendBinding, RuntimeMaxS: req.MaxRuntimeS, GateRepo: req.GateRepo, GateHead: req.GateHead,
		MemoryMaxBytes: req.MemoryMaxBytes, MemoryHighBytes: req.MemoryHighBytes, TasksMax: req.TasksMax,
	}
	if s.SessionDeadline && req.Kind == agent.KindAgent {
		// The controller's deadline stop ends the session; the scope's
		// RuntimeMaxSec is only the backstop, raised so a renewal has room.
		spec.RuntimeMaxS = int(agent.AgentRuntimeCeiling / time.Second)
	}
	if spec.MemoryMaxBytes == 0 {
		spec.MemoryMaxBytes = agent.DefaultMemoryMax
	}
	if spec.MemoryHighBytes == 0 {
		spec.MemoryHighBytes = agent.DefaultMemoryHigh
	}
	if spec.TasksMax == 0 {
		spec.TasksMax = agent.DefaultTasksMax
	}
	if c := memCap(snap); spec.MemoryMaxBytes > c {
		s.logf("run %s: memory_max %d clamped to %d (25%% of host %s RAM, floor %d)", id, spec.MemoryMaxBytes, c, snap.Host.Hid, memSeatFloor)
		spec.MemoryMaxBytes = c
	}
	if spec.MemoryHighBytes > spec.MemoryMaxBytes {
		spec.MemoryHighBytes = spec.MemoryMaxBytes / 6 * 5
	}

	if req.DryRun {
		res, lerr := a.dry.LaunchDryRun(ctx, snap.Host, spec)
		if lerr != nil {
			// The attempt itself failed (transport, unparsable reply): nothing
			// is known about the argv, so it is never a successful dry run.
			s.logf("run %s: dry run: %v", id, lerr)
			release("cancelled")
			p.State = model.PlCancelled
			return outcome{code: http.StatusBadGateway, reason: "dry run failed", launch: &res}
		}
		if res.State == "refused" || len(res.Argv) == 0 {
			// Refused, or failed before any argv was built (validation or
			// set-property): not a successful dry run.
			reason := res.Reason
			if reason == "" {
				reason = "dry run built no argv"
			}
			s.settleFailed(ctx, id, &res, snap, p)
			p.State, p.Launch = model.PlFailed, &res
			return outcome{code: http.StatusUnprocessableEntity, reason: reason, launch: &res}
		}
		// The agent's --dry-run answers state "failed" (the no-exec runner
		// refuses the first command) with the argv it would have run, so a
		// clean reply carrying argv is a successful dry run. Record the
		// result, then free the seat: a dry run never holds one.
		if err := s.Store.SetPlacementState(ctx, id, model.PlLaunching, s.now(), &res); err != nil {
			s.logf("run %s: record dry-run launch: %v", id, err)
		}
		release("cancelled")
		p.State, p.Launch = model.PlCancelled, &res
		return outcome{code: http.StatusOK, launch: &res}
	}

	res, lerr := s.Launcher.Launch(ctx, snap.Host, spec)
	if lerr != nil {
		// The command may have started: never relaunch.
		s.logf("run %s: launch: %v", id, lerr)
		if err := s.Store.SetPlacementState(ctx, id, model.PlStartUnknown, s.now(), nil); err != nil {
			s.logf("run %s: set START_UNKNOWN: %v", id, err)
		}
		p.State = model.PlStartUnknown
		return outcome{code: http.StatusAccepted, reason: "launch outcome unknown"}
	}
	switch res.State {
	case "started":
		t := res.StartedAt
		if t.IsZero() {
			t = s.now()
		}
		if err := s.Store.SetPlacementState(ctx, id, model.PlRunning, t, &res); err != nil {
			s.logf("run %s: set RUNNING: %v", id, err)
		}
		p.State, p.Launch, p.StartedAt = model.PlRunning, &res, &t
		return outcome{code: http.StatusCreated, launch: &res}
	case "refused", "failed":
		s.settleFailed(ctx, id, &res, snap, p)
		p.State, p.Launch = model.PlFailed, &res
		return outcome{code: http.StatusUnprocessableEntity, reason: res.Reason, launch: &res}
	default: // "unknown" and anything unrecognised: the unit may be running
		if err := s.Store.SetPlacementState(ctx, id, model.PlStartUnknown, s.now(), &res); err != nil {
			s.logf("run %s: set START_UNKNOWN: %v", id, err)
		}
		p.State, p.Launch = model.PlStartUnknown, &res
		return outcome{code: http.StatusAccepted, reason: res.Reason, launch: &res}
	}
}

// settleFailed attaches the agent's reply to the LAUNCHING placement
// (LAUNCHING -> LAUNCHING is allowed) and then releases its lease with reason
// "failed", which is the write that moves the placement to FAILED. The release
// runs even when the state write is refused, so the seat is never stranded.
// The release also writes the placement's ledger row.
func (s *Server) settleFailed(ctx context.Context, id string, res *agent.LaunchResult, snap *model.HostSnapshot, fallback *model.Placement) {
	if err := s.Store.SetPlacementState(ctx, id, model.PlLaunching, s.now(), res); err != nil {
		s.logf("run %s: attach launch result: %v", id, err)
	}
	if err := s.endPlacement(ctx, id, "failed", nil, snap, fallback); err != nil {
		s.logf("run %s: release failed: %v", id, err)
	}
}

func (s *Server) handleGetPlacement(w http.ResponseWriter, r *http.Request) {
	p, err := s.Store.Placement(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	b := placementView(p, "", nil, s.aliasFor(r.Context(), p.Hid, nil))
	b.Deadline = p.Deadline(s.now(), s.SessionDeadline)
	if jg, ok := s.Store.(JobGater); ok && p.Request.GateHead != "" {
		g, gerr := jg.JobGate(r.Context(), p.PlacementID)
		if gerr != nil {
			s.logf("placement %s: read gate: %v", p.PlacementID, gerr)
		}
		b.Gate = g
	}
	writeJSON(w, http.StatusOK, b)
}

var knownStates = map[string]bool{
	model.PlQueued: true, model.PlReserved: true, model.PlLaunching: true, model.PlRunning: true,
	model.PlStartUnknown: true, model.PlExited: true, model.PlFailed: true, model.PlPreempted: true,
	model.PlCancelled: true,
}

func (s *Server) handleListPlacements(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var states []string
	if v := q.Get("state"); v != "" {
		for _, st := range strings.Split(v, ",") {
			st = strings.ToUpper(strings.TrimSpace(st))
			if !knownStates[st] {
				writeErr(w, http.StatusBadRequest, "unknown state")
				return
			}
			states = append(states, st)
		}
	}
	limit := 100
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, 500)
	}
	ps, err := s.Store.Placements(r.Context(), states, limit)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := make([]placementBody, 0, len(ps))
	aliases := map[string]string{}
	now := s.now()
	for _, p := range ps {
		b := placementView(p, "", nil, s.aliasFor(r.Context(), p.Hid, aliases))
		b.Deadline = p.Deadline(now, s.SessionDeadline)
		out = append(out, b)
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "fleet.placements.v1", "placements": out})
}
