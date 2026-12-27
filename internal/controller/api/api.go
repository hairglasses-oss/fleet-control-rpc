package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/relayrev"
)

// maxBody bounds every request body.
const maxBody = 1 << 20

// youngAbsenceGrace: a RUNNING placement started less than this long ago is
// never ended on absence from one heartbeat's unit list, which the agent may
// have built before the scope existed (two heartbeat periods).
const youngAbsenceGrace = 2 * agent.HeartbeatEvery

// FlagEnabled reports whether FCP_MULTIHOST is exactly "1". It is read
// on every call; nothing else ("true", "yes", " 1") counts.
func FlagEnabled() bool { return os.Getenv(agent.Flag) == "1" }

// Placer is the placement engine (internal/controller/place) as the api sees it.
type Placer interface {
	Decide(snaps []model.HostSnapshot, req model.Request, now time.Time) model.Decision
}

// DryRunLauncher is implemented by a Launcher that can run the agent's
// `launch --dry-run`: argv built, nothing executed. model.Launcher itself has
// no dry-run parameter.
type DryRunLauncher interface {
	LaunchDryRun(ctx context.Context, h model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error)
}

// RelayObserver is the poller's cache as the api sees it.
type RelayObserver interface {
	Observation(hid string) (relayrev.Observation, bool)
}

// relayApplicability is optionally implemented by a RelayObserver that knows
// which hosts run a relay (relayrev.Poller with -relay-hosts set). A host it
// reports false for is never polled and reads relay not_applicable. An
// observer without it treats every agent-host as having a relay.
type relayApplicability interface {
	Applicable(h model.Host) bool
}

// relayNotApplicable reports whether h is a non-excluded agent-host the relay
// observer says has no relay by design.
func (s *Server) relayNotApplicable(h model.Host) bool {
	a, ok := s.Relay.(relayApplicability)
	return ok && h.Tag == model.TagAgentHost && !a.Applicable(h)
}

// RelayPollCounts is the poller's process-local outcome counter as /metrics
// sees it: counts keyed by accounting.RelayPollOutcomes.
type RelayPollCounts interface {
	Snapshot() map[string]int64
}

// Server is the controller's /v1 handler set.
type Server struct {
	Store    model.Store
	Launcher model.Launcher
	Placer   Placer
	Whois    Whois
	Access   *AccessVerifier
	Services *ServicesFile
	// Exclude is the placement exclusion that /v1/hosts reports as
	// excluded/excluded_reason. Its zero value applies the compiled-in rules.
	Exclude exclude.Policy
	// FleetSteerHaltFile is the harness HALT file (bin/hg-fleet-halt) that
	// POST /v1/run also honours; empty = not consulted.
	FleetSteerHaltFile string
	// Relay supplies the last observed fleet-mesh build per host for
	// /v1/hosts. Nil means /v1/hosts has no relay key. It is read from memory
	// only; /v1/hosts never polls a relay.
	Relay RelayObserver
	// RelayPolls supplies fleet_controller_relay_polls_total on /metrics.
	// Nil exports every outcome at 0.
	RelayPolls RelayPollCounts
	// Aliases are the registry aliases /v1/hosts publishes per hid. Nil
	// publishes none.
	Aliases   AliasIndex
	Teammates TeammatePolicy
	// MetricsAllow lists IPv4 prefixes whose GET/HEAD /metrics is served
	// without tailscale whois (ParseMetricsCIDRs). Empty, the default, keeps
	// whois on every route.
	MetricsAllow []netip.Prefix
	// BackupReceiptDir holds backup-latest.json and backup-drill-latest.json
	// (storebackup.go) for GET /v1/fleet's store_backup. Empty reads null/null.
	BackupReceiptDir string

	Now  func() time.Time
	Flag func() bool
	Rand io.Reader

	// Evidence is called with the placement as finally stored after every
	// POST /v1/run outcome. May be nil.
	Evidence func(p model.Placement)
	// OnJobExit is called once per job placement, right after the receipt that
	// first settles it is recorded, with the placement as stored. It runs on the
	// heartbeat request, so it must not block (main hands it to a goroutine).
	// May be nil.
	OnJobExit func(p model.Placement, r accounting.ExitReceipt)
	// Logf may be nil.
	Logf func(format string, args ...any)

	// QueueRetryCap is the attempts after which a queued request ends
	// queue_retry_cap (0 = 30); QueuePassMax bounds the attempts of one queue
	// pass (0 = 50).
	QueueRetryCap int
	QueuePassMax  int
	// QueueAgeOnly turns decayed fair share off: the queue pass then
	// orders by effective age alone, as before fair share. Zero value: fair share on.
	QueueAgeOnly bool
	// Preempt turns priority preemption on (FCP_PREEMPT=1, default off):
	// the queue pass may stop a running preemptible job for a queued request
	// whose priority is PreemptPriorityGap higher.
	// PreemptMax caps the preemptions one pass starts (0 = 1).
	Preempt    bool
	PreemptMax int
	// SessionDeadline turns session-deadline enforcement on
	// (FCP_SESSION_DEADLINE=1; default off): agents
	// launch with the agent.AgentRuntimeCeiling backstop and the tick stops a
	// RUNNING agent past its soft deadline, at most SessionDeadlineMax per pass
	// (0 = model.SessionDeadlineStopMax). Off, deadlines are shown and counted.
	SessionDeadline    bool
	SessionDeadlineMax int

	deadlineRunning atomic.Bool // one deadline pass in flight (SessionDeadlineTick)
	dlStops         deadlineStops
	queueRunning    atomic.Bool    // one queue pass in flight (QueueTick)
	brakeOn         atomic.Bool    // the partition brake's last state, for transition logs
	stopWG          sync.WaitGroup // stop ladders in flight (WaitStops)
	lockMu          sync.Mutex     // serialises the lock:repo check with CreatePlacement
	rej             rejections     // fleet_placement_rejections_total
	authDeny        authDenials    // fleet_host_auth_denials_total and its throttled log line
	adv             adviseMemory
	recon           reconcileCounters // per-host heartbeat reconcile outcomes
	gens            generationTracker // per-host agent generations, observe-only
	maint           maintNotes        // once-per-condition maintenance tick log
	units           unitSightings     // per-host live placement ids, for duplicate detection
}

type ctxKey struct{}

// NodeFrom returns the tailnet node the request was authenticated as.
func NodeFrom(ctx context.Context) (Node, bool) {
	n, ok := ctx.Value(ctxKey{}).(Node)
	return n, ok
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) flag() bool {
	if s.Flag != nil {
		return s.Flag()
	}
	return FlagEnabled()
}

func (s *Server) rnd() io.Reader {
	if s.Rand != nil {
		return s.Rand
	}
	return rand.Reader
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/healthz", s.handleHealthz)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /v1/accounting/sessions", s.handleMetricSessions)
	mux.HandleFunc("GET /v1/accounting/reconcile", s.handleSpendReconcile)
	mux.HandleFunc("POST /v1/hosts/{hid}/spend", s.handleSpend)
	mux.HandleFunc("GET /v1/hosts", s.handleHosts)
	mux.HandleFunc("GET /v1/advise", s.handleAdvise)
	mux.HandleFunc("GET /v1/sessions", s.handleSessions)
	mux.HandleFunc("GET /v1/sessions/memory", s.handleSessionMemory)
	mux.HandleFunc("GET /v1/resolve", s.handleResolve)
	mux.HandleFunc("GET /v1/fleet", s.handleFleet)
	mux.HandleFunc("GET /v1/codex/walls", s.handleCodexWalls)
	mux.HandleFunc("GET /v1/units/failed", s.handleFailedUnits)
	mux.HandleFunc("GET /v1/notices", s.handleNotices)
	mux.HandleFunc("POST /v1/hosts/{hid}/reserve", s.handleReserve)
	mux.HandleFunc("DELETE /v1/hosts/{hid}/reserve/{id}", s.handleReleaseReservation)
	mux.HandleFunc("PUT /v1/hosts/{hid}", s.handlePutHost)
	mux.HandleFunc("POST /v1/hosts/{hid}/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("PUT /v1/hosts/{hid}/sessions", s.handlePutSessions)
	mux.HandleFunc("PUT /v1/hosts/{hid}/providers", s.handlePutProviders)
	mux.HandleFunc("POST /v1/hosts/{hid}/drain", s.handleDrain)
	mux.HandleFunc("POST /v1/hosts/{hid}/undrain", s.handleUndrain)
	mux.HandleFunc("GET /v1/services", s.handleServices)
	mux.HandleFunc("GET /v1/halt", s.handleHaltGet)
	mux.HandleFunc("POST /v1/halt", s.handleHaltRaise)
	mux.HandleFunc("DELETE /v1/halt", s.handleHaltClear)
	mux.HandleFunc("POST /v2/hosts/{hid}/eligibility", s.handleEligibility)
	mux.HandleFunc("POST /v1/run", s.handleRun)
	mux.HandleFunc("POST /v1/gang", s.handleGang)
	mux.HandleFunc("GET /v1/placements/{id}", s.handleGetPlacement)
	mux.HandleFunc("DELETE /v1/placements/{id}", s.handleCancelPlacement)
	mux.HandleFunc("POST /v1/placements/{id}/stop", s.handleStopPlacement)
	mux.HandleFunc("POST /v1/placements/{id}/renew", s.handleRenewPlacement)
	mux.HandleFunc("GET /v1/placements", s.handleListPlacements)
	mux.HandleFunc("GET /v1/fairshare", s.handleFairShare)
	mux.HandleFunc("POST /v1/maintenance", s.handleMaintenanceAdd)
	mux.HandleFunc("GET /v1/maintenance", s.handleMaintenanceList)
	mux.HandleFunc("GET /v1/maintenance/{id}", s.handleMaintenanceGet)
	mux.HandleFunc("DELETE /v1/maintenance/{id}", s.handleMaintenanceCancel)
	s.registerFleetService(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "no such route")
	})
	return mux
}

// Handler returns the /v1 mux wrapped in the flag and whois middleware.
func (s *Server) Handler() http.Handler {
	mux := s.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.flag() {
			writeErr(w, http.StatusServiceUnavailable, "FCP_MULTIHOST is not enabled")
			return
		}
		// GET/HEAD /metrics from an allowlisted source (no tailnet identity,
		// e.g. the k3s pod proxy) skips whois entirely; see metricsAdmitted.
		if s.metricsAdmitted(r) {
			mux.ServeHTTP(w, r)
			return
		}
		var node Node
		var whoisErr error
		if s.Whois != nil {
			node, whoisErr = s.Whois.Whois(r.Context(), r.RemoteAddr)
		}
		if s.Access != nil {
			hasJWT := strings.TrimSpace(r.Header.Get(cfAccessJWTHeader)) != ""
			hasTunnelSignal := s.Access.hasTunnelSignal(r)
			isTunnelNode := whoisErr == nil && strings.TrimSpace(node.Name) != "" && s.Access.isTunnelNode(node.Name)
			if hasJWT || hasTunnelSignal || (isTunnelNode && s.Access.strictTunnelNodes) {
				if s.Whois != nil && whoisErr == nil {
					if _, ok := s.Teammates.MatchNode(node); ok {
						writeErr(w, http.StatusForbidden, "teammate node may not proxy Cloudflare Access")
						return
					}
					if s.Access.hasTunnelNodes() && !isTunnelNode {
						writeErr(w, http.StatusForbidden, "cf-access request from non-tunnel node")
						return
					}
				} else if !(s.Access.allowLoopback && isLoopbackAddr(r.RemoteAddr)) {
					if hasJWT {
						if _, err := s.Access.VerifyRequest(r.Context(), r, s.now()); err != nil {
							s.logf("cf-access %s %s: %v", r.Method, r.URL.Path, err)
							writeErr(w, accessStatusOf(err), err.Error())
							return
						}
					}
					writeErr(w, http.StatusForbidden, "unknown node")
					return
				}
				ap, err := s.Access.VerifyRequest(r.Context(), r, s.now())
				if err != nil {
					s.logf("cf-access %s %s: %v", r.Method, r.URL.Path, err)
					writeErr(w, accessStatusOf(err), err.Error())
					return
				}
				ctx := context.WithValue(r.Context(), ctxKey{}, ap.Node())
				ctx = context.WithValue(ctx, accessCtxKey{}, ap)
				mux.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}
		if s.Whois == nil {
			writeErr(w, http.StatusForbidden, "unknown node")
			return
		}
		if whoisErr != nil || strings.TrimSpace(node.Name) == "" {
			if whoisErr != nil {
				s.logf("whois %s: %v", hostOf(r.RemoteAddr), whoisErr)
			}
			writeErr(w, http.StatusForbidden, "unknown node")
			return
		}
		// Network reach is not authority: the tailnet ACL lets every admin-owned
		// node reach :8080, so every route but healthz needs a fleet tag
		// (agent-host, svc or mobile). Write routes check more on top.
		if r.URL.Path != "/v1/healthz" {
			if _, ok := s.Teammates.MatchNode(node); ok {
				if !teammateRouteAllowed(r) {
					s.logf("authz: teammate node %s fenced on %s %.80s", node.Name, r.Method, r.URL.Path)
					writeErr(w, http.StatusForbidden, "teammate capability fence: node "+node.Name+" is limited to observe/peer-mail read routes")
					return
				}
			} else if !fleetTagged(node) {
				s.logf("authz: untagged node %s refused on %s %.80s", node.Name, r.Method, r.URL.Path)
				writeErr(w, http.StatusForbidden, "node "+node.Name+" is untagged (needs tag:"+model.TagAgentHost+", tag:"+model.TagSvc+" or tag:"+model.TagMobile+")")
				return
			}
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, node)))
	})
}

// fleetTagged reports whether the node carries any fleet tag.
func fleetTagged(n Node) bool {
	return n.HasTag("tag:"+model.TagAgentHost) || n.HasTag("tag:"+model.TagSvc) || n.HasTag("tag:"+model.TagMobile)
}

// writeJSON writes v as JSON with the given status.
func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(b, '\n'))
}

// writeErr writes {"error": msg}. msg is always a fixed string or built from
// a host id/node name, never from a request body or an environment value.
func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// decodeBody reads one JSON document of at most maxBody bytes into v and
// writes the 400/413 reply itself, returning false.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "body too large")
			return false
		}
		writeErr(w, http.StatusBadRequest, "bad json")
		return false
	}
	if dec.More() {
		writeErr(w, http.StatusBadRequest, "bad json")
		return false
	}
	return true
}

// storeErr maps a Store error to a status. Unexpected errors are logged and
// answered generically.
func (s *Server) storeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, model.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, model.ErrConflict), errors.Is(err, model.ErrEpochFenced), errors.Is(err, model.ErrBadState):
		writeErr(w, http.StatusConflict, "conflict")
	case errors.Is(err, model.ErrNoSeat):
		writeErr(w, http.StatusConflict, "no free seat")
	default:
		s.logf("store: %v", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
	}
}

// authHost enforces the write rule for host routes: the node carries
// tag:agent-host and resolves to hid. It writes the reply and returns false
// when the node does not.
func (s *Server) authHost(w http.ResponseWriter, r *http.Request, hid string) bool {
	node, _ := NodeFrom(r.Context())
	// Each refusal names the check that failed, after the stable
	// "node X is not host Y" prefix, so a caller's log says which one. None of
	// it is secret: GET /v1/hosts lists every hid and registry_name.
	// Every refusal is counted under its reason (fleet_host_auth_denials_total)
	// and logged at most once per authDenialLogEvery for one node, hid and
	// reason, so a host agent posting under the wrong name is visible on the
	// controller side too (node-5 was refused for hours unseen).
	deny := func(reason, why string) bool {
		msg := "node " + node.Name + " is not host " + hid + ": " + why
		if logNow, held := s.authDeny.add(reason, node.Name, hid, s.now()); logNow {
			if held > 0 {
				s.logf("host auth denied %s %s: %s (%d more since the last line)", r.Method, r.URL.Path, msg, held)
			} else {
				s.logf("host auth denied %s %s: %s", r.Method, r.URL.Path, msg)
			}
		}
		writeErr(w, http.StatusForbidden, msg)
		return false
	}
	if !node.HasTag("tag:" + model.TagAgentHost) {
		return deny("untagged", "untagged (needs tag:"+model.TagAgentHost+")")
	}
	h, err := s.Store.Host(r.Context(), hid)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return deny("unknown_hid", "unknown hid")
		}
		s.storeErr(w, err)
		return false
	}
	// A registry alias is one of the host's names too: a re-provisioned host
	// keeps its hid and registry_name and lists its live tailnet hostname as an
	// alias (hid workstation-alpha, alias studio-host-5). The tag check above still applies.
	if !strings.EqualFold(node.Name, h.RegistryName) && !strings.EqualFold(node.Name, h.Hid) && !s.Aliases.Has(h.Hid, node.Name) {
		return deny("name_mismatch", "name mismatch (host "+hid+" is registry name "+h.RegistryName+")")
	}
	return true
}

func (s *Server) canonicalHostHid(ctx context.Context, rawHid string) string {
	cand := s.Aliases.Canonical(rawHid)
	if cand == "" || strings.EqualFold(cand, rawHid) {
		return rawHid
	}
	canonHost, err := s.Store.Host(ctx, cand)
	if err != nil {
		return rawHid
	}
	if rsn, _ := s.Exclude.Reason(canonHost); rsn.Code == exclude.CodeNoRegistryRow {
		return rawHid
	}
	if rawHost, err := s.Store.Host(ctx, rawHid); err == nil {
		if rsn, _ := s.Exclude.Reason(rawHost); rsn.Code != exclude.CodeNoRegistryRow {
			return rawHid
		}
	}
	return canonHost.Hid
}

func (s *Server) visibleSnapshots(ctx context.Context) ([]model.HostSnapshot, error) {
	snaps, err := s.Store.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	return s.filterSupersededSnapshots(snaps), nil
}

func (s *Server) filterSupersededSnapshots(snaps []model.HostSnapshot) []model.HostSnapshot {
	if len(s.Aliases) == 0 {
		return snaps
	}
	registered := make(map[string]bool, len(snaps))
	for _, sn := range snaps {
		if rsn, _ := s.Exclude.Reason(sn.Host); rsn.Code != exclude.CodeNoRegistryRow {
			registered[strings.ToLower(sn.Host.Hid)] = true
		}
	}
	out := make([]model.HostSnapshot, 0, len(snaps))
	for _, sn := range snaps {
		rsn, excluded := s.Exclude.Reason(sn.Host)
		if excluded && rsn.Code == exclude.CodeNoRegistryRow {
			cand := s.Aliases.Canonical(sn.Host.Hid)
			if cand != "" && !strings.EqualFold(cand, sn.Host.Hid) && registered[strings.ToLower(cand)] {
				continue
			}
		}
		out = append(out, sn)
	}
	return out
}

func matchesPathOrCanonical(got, rawHid, canonHid string) bool {
	return got == rawHid || got == canonHid
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "now": s.now().UTC(), "preempt": s.Preempt, "session_deadline": s.SessionDeadline})
}

func (s *Server) handleServices(w http.ResponseWriter, r *http.Request) {
	body, _, ok := s.Services.Current()
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(notReadyServices))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) handlePutHost(w http.ResponseWriter, r *http.Request) {
	rawHid := r.PathValue("hid")
	hid := s.canonicalHostHid(r.Context(), rawHid)
	if !s.authHost(w, r, hid) {
		return
	}
	var rep agent.HostReport
	if !decodeBody(w, r, &rep) {
		return
	}
	if rep.Schema != agent.SchemaHost {
		writeErr(w, http.StatusBadRequest, "schema must be "+agent.SchemaHost)
		return
	}
	if !matchesPathOrCanonical(rep.Hid, rawHid, hid) {
		writeErr(w, http.StatusBadRequest, "hid does not match path")
		return
	}
	rep.Hid = hid
	// The address the controller dials for this host (relay /metrics, drain
	// notices) is the one whois verified for this request, never the host's
	// own claim. tailnet_ip is set to that address, or cleared when the node
	// has none, so a stale value is not kept. A self-reported magicdns is
	// cleared too: drain.Address prefers it over tailnet_ip.
	node, _ := NodeFrom(r.Context())
	if rep.Report.Facts == nil {
		rep.Report.Facts = map[string]string{}
	}
	ip, _ := tailnetIP(node.IP)
	rep.Report.Facts["tailnet_ip"] = ip
	rep.Report.Facts["magicdns"] = ""
	now := s.now()
	if err := s.Store.ApplyHostReport(r.Context(), rep, now); err != nil {
		s.storeErr(w, err)
		return
	}
	// codexwall.* facts: a store that writes them inside ApplyHostReport's own
	// transaction says so (codexWallInReport); otherwise they are stored by the
	// optional CodexWallApplier right after the report (a store with neither
	// keeps none).
	if _, inReport := s.Store.(codexWallInReport); inReport {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if a, ok := s.Store.(CodexWallApplier); ok {
		if err := a.ApplyCodexWall(r.Context(), rep.Hid, rep.Report.Facts, now); err != nil {
			s.storeErr(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePutSessions(w http.ResponseWriter, r *http.Request) {
	rawHid := r.PathValue("hid")
	hid := s.canonicalHostHid(r.Context(), rawHid)
	if !s.authHost(w, r, hid) {
		return
	}
	var body model.SessionsBody
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Schema != model.SchemaSessions {
		writeErr(w, http.StatusBadRequest, "schema must be "+model.SchemaSessions)
		return
	}
	if !matchesPathOrCanonical(body.Host, rawHid, hid) {
		writeErr(w, http.StatusBadRequest, "host does not match path")
		return
	}
	body.Host = hid
	if err := s.Store.ReplaceSessions(r.Context(), hid, body, s.now()); err != nil {
		s.storeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	rawHid := r.PathValue("hid")
	hid := s.canonicalHostHid(r.Context(), rawHid)
	if !s.authHost(w, r, hid) {
		return
	}
	var hb agent.Heartbeat
	if !decodeBody(w, r, &hb) {
		return
	}
	if hb.Schema != agent.SchemaHeartbeat {
		writeErr(w, http.StatusBadRequest, "schema must be "+agent.SchemaHeartbeat)
		return
	}
	if !matchesPathOrCanonical(hb.Hid, rawHid, hid) {
		writeErr(w, http.StatusBadRequest, "hid does not match path")
		return
	}
	hb.Hid = hid
	for _, u := range hb.Usage {
		if err := agent.ValidateFinalUsage(u); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if len(hb.JobExits) > agent.MaxJobExits {
		writeErr(w, 400, "too many job receipts")
		return
	}
	for _, receipt := range hb.JobExits {
		if err := receipt.Validate(); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}
	now := s.now()
	ctx := r.Context()
	// held: receipts neither recorded nor refused for good (not acknowledged, so
	// the agent sends them again). A refused receipt (conflict, unknown
	// placement) is acknowledged so the agent drops it: it can never record,
	// and one such receipt used to fail the whole heartbeat, so no lease on the
	// host renewed.
	held := map[string]bool{}
	var refused []string
	for _, receipt := range hb.JobExits {
		// First settlement only: a placement has no exit code until its receipt
		// is recorded, and a replayed receipt changes nothing.
		before, berr := s.Store.Placement(ctx, receipt.PlacementID)
		if err := s.Store.RecordJobExit(ctx, hid, receipt, s.snapshotOf(ctx, hid), now); err != nil {
			switch {
			case errors.Is(err, model.ErrConflict), errors.Is(err, model.ErrNotFound):
				s.logf("heartbeat %s: job exit %s refused and dropped: %v", hid, receipt.PlacementID, err)
				refused = append(refused, receipt.PlacementID)
				continue
			case errors.Is(err, model.ErrBadState):
				s.logf("heartbeat %s: job exit %s held (placement not launched): %v", hid, receipt.PlacementID, err)
				held[receipt.PlacementID] = true
				continue
			}
			s.storeErr(w, err)
			return
		}
		if s.OnJobExit != nil && berr == nil && before.ExitCode == nil {
			if after, err := s.Store.Placement(ctx, receipt.PlacementID); err == nil && after.ExitCode != nil {
				s.OnJobExit(after, receipt)
			}
		}
	}
	res, err := s.Store.Renew(ctx, hb, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	// Uptime is observation only: a failure to record it never fails the
	// heartbeat that renewed the leases.
	if us, ok := s.Store.(model.UptimeStore); ok {
		if err := us.RecordUptime(ctx, hid, now); err != nil {
			s.logf("heartbeat %s: record uptime: %v", hid, err)
		}
	}
	s.adv.record(hid, hb, now)
	if res.Outcomes == nil {
		res.Outcomes = []model.RenewOutcome{}
	}
	for _, oc := range res.Outcomes {
		if oc.Verdict == "renewed" && oc.PlacementID != "" {
			p, perr := s.Store.Placement(ctx, oc.PlacementID)
			if perr == nil && p.State == model.PlStartUnknown {
				if err := s.Store.SetPlacementState(ctx, oc.PlacementID, model.PlRunning, now, nil); err != nil {
					s.logf("heartbeat %s: placement %s settle START_UNKNOWN to RUNNING: %v", hid, oc.PlacementID, err)
				}
			}
		}
	}
	for _, l := range res.Absent {
		oc := model.RenewOutcome{Unit: l.Unit, PlacementID: l.PlacementID}
		p, perr := s.Store.Placement(ctx, l.PlacementID)
		switch {
		case perr != nil:
			s.logf("heartbeat %s: placement %s: %v", hid, l.PlacementID, perr)
			oc.Verdict, oc.Reason = "absent", "placement unreadable"
		case p.State != model.PlRunning:

			// RESERVED, LAUNCHING and START_UNKNOWN: the unit may not exist
			// yet or its state is unknown; never release on absence alone.
			oc.Verdict, oc.Reason = "absent", "awaiting unit"
		case p.StartedAt != nil && now.Sub(*p.StartedAt) < youngAbsenceGrace:
			// The inventory may predate the launch: a heartbeat the agent built
			// before systemd-run created the scope can arrive just after the
			// placement went RUNNING. Observed: gate job
			// 01arz3ndektsv4rrffq69g5fa2 read EXITED almost immediately after it started while
			// it ran for minutes, its seat and repo lock released. The next
			// heartbeat lists the unit, or reports it absent again past the grace.
			oc.Verdict, oc.Reason = "absent", "started under the absence grace"
		default:
			if rerr := s.endPlacement(ctx, l.PlacementID, "unit_absent", nil, s.snapshotOf(ctx, hid), &p); rerr != nil {
				s.logf("heartbeat %s: release %s: %v", hid, l.PlacementID, rerr)
				oc.Verdict, oc.Reason = "absent", "release failed"
			} else {
				oc.Verdict, oc.Reason = "released", "unit_absent"
			}
		}
		res.Outcomes = append(res.Outcomes, oc)
	}
	s.recon.record(hid, res.Outcomes, now)
	if kind := s.gens.record(hid, hb.Generation, now); kind != "" {
		s.logf("heartbeat %s: agent generation changed (%s)", hid, kind)
	}
	for pid, others := range s.units.record(hid, hb.Units, now) {
		s.logf("heartbeat %s: duplicate placement %s also live on %v", hid, pid, others)
	}
	if len(hb.Usage) > 0 {
		if err := s.Store.RecordUsage(ctx, hid, hb.Usage); err != nil {
			s.logf("heartbeat %s: accounting: %v", hid, err)
			// Allow the next heartbeat to retry retained slice accounting.
			s.storeErr(w, err)
			return
		}
	}
	for _, receipt := range hb.JobExits {
		if !held[receipt.PlacementID] {
			res.JobExitAcknowledged = append(res.JobExitAcknowledged, receipt.PlacementID)
		}
	}
	res.JobExitRefused = refused
	writeJSON(w, http.StatusOK, res)
}
