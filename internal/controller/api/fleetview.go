package api

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// SchemaFleet is the GET /v1/fleet document schema.
const SchemaFleet = "fleet.snapshot.v1"

// Heartbeat freshness of one host in GET /v1/fleet.
const (
	freshFresh = "FRESH" // last heartbeat within the lease TTL
	freshStale = "STALE" // last heartbeat older than the lease TTL
	freshNever = "NEVER" // no heartbeat was ever recorded
)

// maxFleetPlacements bounds the active-placement read. A fleet with more
// active placements than this is reported as truncated, never as exact.
const maxFleetPlacements = 5000

// activePlacementStates are the placement states that still hold, or are about
// to hold, work: everything not terminal. START_UNKNOWN counts because its
// seat stays fenced until the launch is resolved.
var activePlacementStates = []string{
	model.PlQueued, model.PlReserved, model.PlLaunching, model.PlRunning, model.PlStartUnknown,
}

// sessionList is one host's last session list as the store holds it. Stale is
// the store's own rule (no list ever received, or older than
// model.SessionsStaleOver); stale rows are kept, never deleted.
type sessionList struct {
	Rows  []model.Session
	Stale bool
}

// loadSessionLists reads each snapshot host's list once. Every read-only view
// that needs sessions (advise, fleet, sessions feed) goes through it.
func (s *Server) loadSessionLists(ctx context.Context, snaps []model.HostSnapshot, now time.Time) (map[string]sessionList, error) {
	out := make(map[string]sessionList, len(snaps))
	for _, sn := range snaps {
		rows, stale, err := s.Store.Sessions(ctx, sn.Host.Hid, now)
		if err != nil {
			return nil, err
		}
		out[sn.Host.Hid] = sessionList{Rows: rows, Stale: stale}
	}
	return out, nil
}

// unknownParam returns "unknown parameter <k>" for the first query key not in
// allowed, "" when every key is allowed.
func unknownParam(r *http.Request, allowed ...string) string {
	for k := range r.URL.Query() {
		ok := false
		for _, a := range allowed {
			ok = ok || a == k
		}
		if !ok {
			return "unknown parameter " + k
		}
	}
	return ""
}

func freshnessOf(hb *time.Time, now time.Time) string {
	switch {
	case hb == nil:
		return freshNever
	case now.Sub(*hb) <= model.LeaseTTL:
		return freshFresh
	}
	return freshStale
}

// fleetSessionsView is a host's session count. Count is null when the list is
// stale and empty: the controller then cannot tell "reported none" from "never
// reported", and unknown is never shown as zero.
type fleetSessionsView struct {
	Count *int `json:"count"`
	Stale bool `json:"stale"`
}

type fleetHostView struct {
	Hid          string `json:"hid"`
	RegistryName string `json:"registry_name"`
	Tag          string `json:"tag"`
	State        string `json:"state"`
	Verified     bool   `json:"verified"`
	// Excluded is the full placement-exclusion verdict, as /v1/hosts shows it.
	Excluded       bool   `json:"excluded"`
	ExcludedReason string `json:"excluded_reason,omitempty"`
	// ExcludedCode is the stable code of the primary exclusion rule, present
	// exactly when excluded_reason is (see hostView.ExcludedCode).
	ExcludedCode    string         `json:"excluded_code,omitempty"`
	Tier            string         `json:"tier,omitempty"`
	HeartbeatStatus string         `json:"heartbeat_status,omitempty"`
	Labels          map[string]any `json:"labels"`
	Seats           seatsView      `json:"seats"`
	// Load is null until the host has sent a heartbeat.
	Load        *loadView         `json:"load"`
	Deploy      deployView        `json:"deploy"`
	Sessions    fleetSessionsView `json:"sessions"`
	Placements  map[string]int    `json:"placements"` // active placements on this host by kind
	Freshness   string            `json:"freshness"`
	HeartbeatAt *time.Time        `json:"heartbeat_at"`
	// Liveness is the two-stage reading: FRESH, UNKNOWN (silent past the
	// lease TTL), LOST (silent past lost_after) or NEVER. It settles nothing.
	Liveness string `json:"liveness"`
	// PlacementsAtRisk counts this host's launching, running and start-unknown
	// placements by state while it is UNKNOWN or LOST: work that may still be
	// running and whose seats stay fenced. Empty while the host is FRESH.
	PlacementsAtRisk map[string]int `json:"placements_at_risk"`
	// Providers is the judged provider-walled state; see providers.go.
	Providers providersView `json:"providers"`
	// HotProc is the flagged-process report (hotproc.go); null only when the
	// store cannot read host facts.
	HotProc *hotProcView `json:"hotproc"`
	// GitSync is the per-checkout git-sync report (gitsync.go); null only when
	// the store keeps no gitsync facts.
	GitSync *gitSyncView `json:"gitsync"`
	// CodexWall is the Codex usage-wall report (codexwall.go); null only when the
	// store keeps no codexwall facts.
	CodexWall *codexWallView `json:"codexwall"`
	// Tools is the agent-CLI capability row (toolcaps.go); null only when
	// the store keeps no tool facts.
	Tools       *toolCapsView    `json:"tools"`
	ComputeUnit *computeUnitView `json:"compute_unit,omitempty"`
	// Reconcile is this controller process's tally of the host's heartbeat
	// reconcile outcomes (reconcilecount.go); null until it has counted one.
	Reconcile *reconcileView `json:"reconcile"`
	// Generation is the host agent's boot id and process start as this
	// controller process last saw them, with reboot / agent_restart change
	// counts (generation.go); null until a heartbeat carried one.
	Generation *generationView `json:"generation"`
}

type fleetCounts struct {
	Hosts int `json:"hosts"`
	Fresh int `json:"fresh"`
	Stale int `json:"stale"`
	Never int `json:"never"`
	// Unknown and Lost split Stale by the two-stage liveness.
	Unknown int `json:"unknown"`
	Lost    int `json:"lost"`
	// DuplicatePlacements is len(duplicate_placements).
	DuplicatePlacements int `json:"duplicate_placements"`
	// ToolsComplete counts hosts whose tools row is complete.
	ToolsComplete int `json:"tools_complete"`
	// Sessions counts rows from non-stale lists; SessionsStale counts rows from
	// stale lists, which are the last report and not live.
	Sessions      int `json:"sessions"`
	SessionsStale int `json:"sessions_stale"`
	// PlacementsActive counts every active placement, including one with no host yet.
	PlacementsActive int `json:"placements_active"`
	// PlacementsQueued counts the active placements waiting in the admission
	// queue (they sent max_wait_s and hold no seat); it is part of
	// PlacementsActive.
	PlacementsQueued int `json:"placements_queued"`
	// PlacementsStopping counts the active placements with a stop in flight
	// (a stop block whose ladder has not ended and whose deadline has not
	// passed); it is part of PlacementsActive.
	PlacementsStopping int `json:"placements_stopping"`
}

type fleetDoc struct {
	Schema      string      `json:"schema"`
	GeneratedAt time.Time   `json:"generated_at"`
	Counts      fleetCounts `json:"counts"`
	// PartitionBrake is engaged while more than half of the heartbeating
	// agent hosts are silent; the queue pass makes no attempts meanwhile.
	PartitionBrake model.PartitionBrake `json:"partition_brake"`
	// LostAfterS is the second liveness stage, in seconds.
	LostAfterS int `json:"lost_after_s"`
	// DuplicatePlacements lists placement ids that two or more hosts' fresh
	// heartbeats report as live units (dupplacement.go); never null.
	DuplicatePlacements []dupPlacementView `json:"duplicate_placements"`
	AdvisePick          *string            `json:"advise_pick"`
	Hosts               []fleetHostView    `json:"hosts"`
	// PlacementsTruncated is true when the active-placement read hit its bound,
	// so placements counts are a lower bound.
	PlacementsTruncated bool `json:"placements_truncated"`
	// StoreBackup is the age of the newest verified controller-store backup and
	// of the newest passing restore drill (storebackup.go).
	StoreBackup *storeBackupView `json:"store_backup"`
	Note        string           `json:"note"`
}

const fleetNote = "a host marked STALE or NEVER shows its last report, not its present state; " +
	"sessions.stale is true when the host's session list is older than its freshness limit; " +
	"advise_pick is the pick GET /v1/advise returns with default limits and is advice only; " +
	"store_backup blocks read state observed, absent or error, and absent or error is never age 0; " +
	"liveness UNKNOWN or LOST settles nothing: placements_at_risk may still be running and their seats stay fenced; " +
	"reconcile counts live in controller memory from reconcile.since and restart at zero with the controller; " +
	"duplicate_placements reads only heartbeats within the lease TTL and settles nothing"

// handleFleet answers "what is the fleet doing" in one document: every host's
// state, seats, load, deploy, sessions and active placements, plus the advise
// pick. It reads only.
func (s *Server) handleFleet(w http.ResponseWriter, r *http.Request) {
	if bad := unknownParam(r); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	ctx := r.Context()
	now := s.now()
	snaps, err := s.visibleSnapshots(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Host.Hid < snaps[j].Host.Hid })
	lists, err := s.loadSessionLists(ctx, snaps, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	provs, err := s.loadProviders(ctx, snaps, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	pls, err := s.Store.Placements(ctx, activePlacementStates, maxFleetPlacements)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	byHost := map[string]map[string]int{}
	atRisk := map[string]map[string]int{}
	queued, stopping := 0, 0
	for _, p := range pls {
		switch p.State {
		case model.PlLaunching, model.PlRunning, model.PlStartUnknown:
			if p.Hid != "" {
				if atRisk[p.Hid] == nil {
					atRisk[p.Hid] = map[string]int{}
				}
				atRisk[p.Hid][p.State]++
			}
		}
		if p.State == model.PlQueued && p.Queue != nil {
			queued++
		}
		if p.Stop != nil && p.Stop.InFlight(now) {
			stopping++
		}
		if byHost[p.Hid] == nil {
			byHost[p.Hid] = map[string]int{}
		}
		byHost[p.Hid][p.Kind]++
	}
	doc := fleetDoc{
		Schema: SchemaFleet, GeneratedAt: now.UTC(), Hosts: []fleetHostView{}, Note: fleetNote,
		PlacementsTruncated: len(pls) >= maxFleetPlacements,
		StoreBackup:         s.storeBackupFor(now),
	}
	hostRows := make([]model.Host, 0, len(snaps))
	for _, sn := range snaps {
		hostRows = append(hostRows, sn.Host)
	}
	doc.PartitionBrake = model.PartitionBrakeOf(hostRows, now)
	doc.LostAfterS = int(model.HostLostAfter / time.Second)
	doc.DuplicatePlacements = s.units.duplicates(now)
	doc.Counts.DuplicatePlacements = len(doc.DuplicatePlacements)
	doc.Counts.PlacementsActive = len(pls)
	doc.Counts.PlacementsQueued = queued
	doc.Counts.PlacementsStopping = stopping
	ref := newestDeploy(snaps, now)
	for _, sn := range snaps {
		h := sn.Host
		l := lists[h.Hid]
		labels, _ := labelsView(sn.Labels)
		rsn, excluded := s.Exclude.Reason(h)
		why := rsn.Text
		fresh := freshnessOf(h.LastHeartbeat, now)
		live := model.HostLiveness(h.LastHeartbeat, now)
		tier := s.Teammates.Tier(h.Hid)
		hbStatus := ""
		if s.Teammates.NoHeartbeatExpected(h.Hid) {
			hbStatus = model.LiveNoHeartbeatExpected
			if h.LastHeartbeat == nil {
				fresh = model.LiveNoHeartbeatExpected
				live = model.LiveNoHeartbeatExpected
			}
		}
		v := fleetHostView{
			Hid: h.Hid, RegistryName: h.RegistryName, Tag: "tag:" + h.Tag, State: h.State,
			Verified: h.VerifiedAt != nil, Excluded: excluded, ExcludedReason: why, ExcludedCode: rsn.Code,
			Tier: tier, HeartbeatStatus: hbStatus, Labels: labels,
			Seats:            seatsView{Total: sn.SeatsTotal, Leased: len(sn.Leases), Free: sn.SeatsFree},
			Load:             loadFor(sn, len(l.Rows), l.Stale, now),
			Deploy:           deployFor(h.Deploy, ref, now),
			Sessions:         fleetSessionsView{Stale: l.Stale},
			Placements:       map[string]int{},
			Freshness:        fresh,
			HeartbeatAt:      h.LastHeartbeat,
			Liveness:         live,
			PlacementsAtRisk: map[string]int{},
			Providers:        provs[h.Hid],
			Reconcile:        s.recon.view(h.Hid),
			Generation:       s.gens.view(h.Hid),
		}
		switch v.Liveness {
		case model.LiveUnknown, model.LiveLost:
			for st, n := range atRisk[h.Hid] {
				v.PlacementsAtRisk[st] = n
			}
			if v.Liveness == model.LiveUnknown {
				doc.Counts.Unknown++
			} else {
				doc.Counts.Lost++
			}
		}
		hp, err := s.hotProcFor(ctx, h.Hid, now)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		v.HotProc = hp
		gs, err := s.gitSyncFor(ctx, h.Hid, now)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		v.GitSync = gs
		cw, err := s.codexWallFor(ctx, h.Hid, now)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		v.CodexWall = cw
		tc, err := s.toolCapsFor(ctx, h.Hid, now)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		v.Tools = tc
		if tc != nil && tc.Complete {
			doc.Counts.ToolsComplete++
		}
		if fr, ok := s.Store.(model.HostFactsReader); ok {
			hf, err := fr.HostFacts(ctx, h.Hid)
			if err != nil {
				s.storeErr(w, err)
				return
			}
			v.ComputeUnit = computeUnitOf(hf)
		}
		if !(l.Stale && len(l.Rows) == 0) {
			n := len(l.Rows)
			v.Sessions.Count = &n
		}
		if l.Stale {
			doc.Counts.SessionsStale += len(l.Rows)
		} else {
			doc.Counts.Sessions += len(l.Rows)
		}
		for k, n := range byHost[h.Hid] {
			v.Placements[k] = n
		}
		switch v.Freshness {
		case freshFresh:
			doc.Counts.Fresh++
		case freshStale:
			doc.Counts.Stale++
		case model.LiveNoHeartbeatExpected:
		default:
			doc.Counts.Never++
		}
		doc.Hosts = append(doc.Hosts, v)
	}
	doc.Counts.Hosts = len(doc.Hosts)
	doc.AdvisePick = s.buildAdvise(snaps, lists, provs, defaultAdviseLimits(), now).Pick
	writeJSON(w, http.StatusOK, doc)
}
