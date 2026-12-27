package api

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type hostsDoc struct {
	Schema      string     `json:"schema"`
	GeneratedAt time.Time  `json:"generated_at"`
	Hosts       []hostView `json:"hosts"`
	// StateCounts: see stateCounts (hostfacts.go).
	StateCounts map[string]int `json:"state_counts"`
}

type seatsView struct {
	Total  int `json:"total"`
	Leased int `json:"leased"`
	Free   int `json:"free"`
}

type sessionView struct {
	SessionID  string    `json:"session_id"`
	Name       string    `json:"name,omitempty"`
	NameSource string    `json:"name_source,omitempty"`
	Tool       string    `json:"tool"`
	Kind       string    `json:"kind,omitempty"`
	Status     string    `json:"status,omitempty"`
	Cwd        string    `json:"cwd,omitempty"`
	Pid        int       `json:"pid,omitempty"`
	Tmux       string    `json:"tmux,omitempty"`
	JobID      string    `json:"job_id,omitempty"`
	Inbox      string    `json:"inbox"` // enum uds|tmux|none, never a path
	SeenAt     time.Time `json:"seen_at"`
}

type hostView struct {
	Hid          string `json:"hid"`
	RegistryName string `json:"registry_name"`
	MagicDNS     string `json:"magicdns,omitempty"`
	TailnetIP    string `json:"tailnet_ip,omitempty"`
	LanIP        string `json:"lan_ip,omitempty"`
	Site         string `json:"site,omitempty"`
	// Aliases are the host's registry aliases (AliasIndex); absent when it has
	// none. A reader may match a name against them; the excluded verdict below
	// applies to every name the row answers to.
	Aliases []string `json:"aliases,omitempty"`
	// Excluded is the controller's full placement-exclusion verdict (compiled-in names plus
	// the registry policy). Always present: a reader treats its absence as
	// excluded.
	Excluded       bool   `json:"excluded"`
	ExcludedReason string `json:"excluded_reason,omitempty"`
	// ExcludedCode is the short stable code of the primary exclusion rule
	// (exclude.Reason.Code, e.g. third-party-shared); present exactly when
	// excluded_reason is. excluded_reason stays the human text string: the
	// mesh relays decode it as a string.
	ExcludedCode     string         `json:"excluded_code,omitempty"`
	PeerMailAllowed  bool           `json:"peer_mail_allowed,omitempty"`
	Tier             string         `json:"tier,omitempty"`
	HeartbeatStatus  string         `json:"heartbeat_status,omitempty"`
	Tags             []string       `json:"tags"`
	State            string         `json:"state"`
	Verified         bool           `json:"verified"`
	VerifiedAt       *time.Time     `json:"verified_at"`
	Labels           map[string]any `json:"labels"`
	LabelsObservedAt *time.Time     `json:"labels_observed_at"`
	Seats            seatsView      `json:"seats"`
	HeartbeatAt      *time.Time     `json:"heartbeat_at"`
	// Load is the host's load and PSI as of its last heartbeat (see advise.go).
	// Absent until the host has sent one.
	Load      *loadView `json:"load,omitempty"`
	LeaseTTLS int       `json:"lease_ttl_s"`
	// Liveness is FRESH, UNKNOWN, LOST or NEVER (model.HostLiveness);
	// LostAfterS is the second stage. A read only: it settles nothing.
	Liveness     string `json:"liveness"`
	LostAfterS   int    `json:"lost_after_s"`
	AgentVersion string `json:"agent_version,omitempty"`
	// StateNotify is false only for a host draining quietly (drain with
	// "notify": false, no session messages); omitted otherwise.
	StateNotify *bool `json:"state_notify,omitempty"`
	// Iperf3 is the host's newest observed iperf3 sample to its ping peer (one
	// path, hid -> peer); absent when none was stored. fresh is the same 2 h
	// rule as fleet_net_iperf3_fresh. Per-path data lives here, never in a
	// Prometheus label.
	Iperf3 *iperf3View `json:"iperf3,omitempty"`
	// Relay is the host's fleet-mesh relay build as the controller last read it
	// from the relay's /metrics. Absent when the host was never polled.
	Relay *relayView `json:"relay,omitempty"`
	// Deploy is the freshness of the fleet scripts deploy checkout. Always
	// present: a registered host that never reported shows {"state":"unknown"}.
	Deploy             deployView    `json:"deploy"`
	SessionsObservedAt *time.Time    `json:"sessions_observed_at"`
	SessionsStale      bool          `json:"sessions_stale"`
	Sessions           []sessionView `json:"sessions"`

	// Compositor, HostMap and ClaudeSlot: see hostfacts.go. Each is absent
	// until a probe report carried it.
	Compositor string          `json:"compositor,omitempty"`
	HostMap    *hostMapView    `json:"host_map,omitempty"`
	ClaudeSlot *claudeSlotView `json:"claude_slot,omitempty"`
	// HotProc: see hotproc.go. Present whenever the store can read host facts;
	// state absent when the host's reports carry no hotproc.state.
	HotProc *hotProcView `json:"hotproc,omitempty"`
	// GitSync: see gitsync.go. Present whenever the store keeps gitsync facts;
	// state absent when the host's latest report carried no gitsync.state.
	GitSync *gitSyncView `json:"gitsync,omitempty"`
	// CodexWall: see codexwall.go. Present whenever the store keeps codexwall
	// facts; state absent when the host's latest report carried no
	// codexwall.state.
	CodexWall *codexWallView `json:"codexwall,omitempty"`
	// Tools: see toolcaps.go. Present whenever the store keeps tool facts;
	// state absent when the host's latest report carried none.
	Tools *toolCapsView `json:"tools,omitempty"`
	// Resources: see resources.go. Absent until a probe report
	// carried disk.* or the memory facts.
	Resources   *resourcesView   `json:"resources,omitempty"`
	ComputeUnit *computeUnitView `json:"compute_unit,omitempty"`
	// Uptime: heartbeat coverage over 24 h and 7 d (resources.go).
	// Absent until the controller has recorded a heartbeat minute for the host.
	Uptime *uptimeView `json:"uptime,omitempty"`

	// Providers is the host's judged provider-walled state, claude and codex
	// (providers.go). Present on GET /v1/hosts (unknown until the host
	// reports); the drain and undrain replies do not load it and omit it.
	Providers providersView `json:"providers,omitempty"`
}

// relayView is the observed relay build. State is the fixed enum ok | error |
// not_applicable. not_applicable (reason "not_enrolled") is a non-excluded
// agent-host outside the controller's -relay-hosts list: no relay is expected
// there, nothing was polled, and no other field is set. Error is a short fixed
// reason the last poll failed (state error); revision and modified then keep
// the last success.
// modified is present only beside a revision: with no build ever read there is
// nothing for it to describe, so it is omitted rather than reported false.
// observed_at is when the revision was read (or, if none ever was, when the
// last failed attempt ran).
type relayView struct {
	State      string     `json:"state"`
	Reason     string     `json:"reason,omitempty"`
	Revision   string     `json:"revision,omitempty"`
	Modified   *bool      `json:"modified,omitempty"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// Relay states of relayView.State; the gauge states are in accounting.
const (
	relayStateOK  = "ok"
	relayStateErr = "error"
	relayStateNA  = "not_applicable"
)

// deployView states: current and behind need a fresh observed reading; every
// other case (never reported, absent or error on the host, older than
// deployFreshFor) is unknown, never current.
type deployView struct {
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"` // never_reported | absent | error | stale | no_commit_time
	Sha         string     `json:"sha,omitempty"`
	CommittedAt *time.Time `json:"committed_at,omitempty"`
	Timer       string     `json:"timer,omitempty"`
	LastTrigger *time.Time `json:"last_trigger,omitempty"`
	ObservedAt  *time.Time `json:"observed_at,omitempty"`
}

// deployFreshFor is how long a deploy reading counts: older than this, the
// host is unknown and also stops being the reference for "newest".
const deployFreshFor = 15 * time.Minute

type iperf3View struct {
	Peer  string    `json:"peer"`
	Mbps  float64   `json:"mbps"`
	At    time.Time `json:"at"`
	AgeS  int64     `json:"age_s"`
	Fresh bool      `json:"fresh"`
	// PrevMbps/PrevAt: the sample this one replaced on the same peer, so a
	// reader can take the lower of the last two. Absent when there is none.
	PrevMbps *float64   `json:"prev_mbps,omitempty"`
	PrevAt   *time.Time `json:"prev_at,omitempty"`
	// FloorMbps is the lowest mbps over the samples on this same peer in the
	// last 24 h (the current one included); Samples is how many rows it used;
	// FloorWindowS is the age in seconds of the oldest of them, so a floor
	// built from two samples minutes apart reads as thin. Absent unless at
	// least two samples exist.
	FloorMbps    *float64 `json:"floor_mbps,omitempty"`
	Samples      int      `json:"samples,omitempty"`
	FloorWindowS int      `json:"floor_window_s,omitempty"`
}

// labelsView renders labels as {axis: value}; st is an array, a value with
// the "unknown:" prefix is null so a reader never mistakes it for a class.
func labelsView(labels map[string]model.Label) (map[string]any, *time.Time) {
	out := make(map[string]any, len(labels))
	var newest *time.Time
	for axis, l := range labels {
		t := l.ObservedAt
		if newest == nil || t.After(*newest) {
			newest = &t
		}
		switch {
		case strings.HasPrefix(l.Value, "unknown:"):
			out[axis] = nil
		case axis == "st":
			parts := []string{}
			for _, p := range strings.Split(l.Value, ",") {
				if p = strings.TrimSpace(p); p != "" {
					parts = append(parts, p)
				}
			}
			out[axis] = parts
		default:
			out[axis] = l.Value
		}
	}
	return out, newest
}

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.now()
	snaps, err := s.visibleSnapshots(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Host.Hid < snaps[j].Host.Hid })
	doc := hostsDoc{Schema: model.SchemaHosts, GeneratedAt: now.UTC(), Hosts: []hostView{}}
	provs, err := s.loadProviders(ctx, snaps, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	ref := newestDeploy(snaps, now)
	ups, err := s.loadUptimes(ctx, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	for _, sn := range snaps {
		v, err := s.buildHostView(ctx, sn, now)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		v.Uptime = ups.viewFor(sn.Host.Hid)
		v.Deploy = deployFor(sn.Host.Deploy, ref, now)
		v.Providers = provs[sn.Host.Hid]
		doc.Hosts = append(doc.Hosts, v)
	}
	doc.StateCounts = stateCounts(doc.Hosts)
	writeJSON(w, http.StatusOK, doc)
}

// buildHostView renders one snapshot with its sessions as the /v1/hosts entry.
func (s *Server) buildHostView(ctx context.Context, sn model.HostSnapshot, now time.Time) (hostView, error) {
	h := sn.Host
	sessions, stale, err := s.Store.Sessions(ctx, h.Hid, now)
	if err != nil {
		return hostView{}, err
	}
	labels, obs := labelsView(sn.Labels)
	rsn, excluded := s.Exclude.Reason(h)
	why := rsn.Text
	liveness := model.HostLiveness(h.LastHeartbeat, now)
	tier := s.Teammates.Tier(h.Hid)
	hbStatus := ""
	if s.Teammates.NoHeartbeatExpected(h.Hid) {
		hbStatus = model.LiveNoHeartbeatExpected
		if h.LastHeartbeat == nil {
			liveness = model.LiveNoHeartbeatExpected
		}
	}
	v := hostView{
		Hid: h.Hid, RegistryName: h.RegistryName, MagicDNS: h.MagicDNS, TailnetIP: h.TailnetIP,
		LanIP: h.LanIP, Site: h.Site,
		Tags: []string{"tag:" + h.Tag}, State: h.State,
		Verified: h.VerifiedAt != nil, VerifiedAt: h.VerifiedAt,
		Labels: labels, LabelsObservedAt: obs,
		Seats:       seatsView{Total: sn.SeatsTotal, Leased: len(sn.Leases), Free: sn.SeatsFree},
		HeartbeatAt: h.LastHeartbeat, LeaseTTLS: int(model.LeaseTTL / time.Second),
		Liveness: liveness, LostAfterS: int(model.HostLostAfter / time.Second),
		AgentVersion: h.AgentVersion, SessionsStale: stale, Sessions: []sessionView{},
		Excluded: excluded, ExcludedReason: why, ExcludedCode: rsn.Code, PeerMailAllowed: s.Teammates.PeerMailAllowed(h.Hid),
		Tier: tier, HeartbeatStatus: hbStatus, StateNotify: quietFlag(h),
		Aliases: s.Aliases.For(h.Hid),
	}
	v.Load = loadFor(sn, len(sessions), stale, now)
	if smp := h.Iperf3; smp != nil {
		age := now.Sub(smp.At)
		v.Iperf3 = &iperf3View{
			Peer: smp.Peer, Mbps: smp.Mbps, At: smp.At.UTC(), AgeS: int64(age / time.Second),
			Fresh: age < accounting.Iperf3FreshWindow, PrevMbps: smp.PrevMbps,
		}
		if smp.PrevAt != nil {
			t := smp.PrevAt.UTC()
			v.Iperf3.PrevAt = &t
		}
		if fr, ok := s.Store.(model.Iperf3FloorReader); ok {
			fl, err := fr.Iperf3Floor(ctx, h.Hid, smp.Peer, now)
			if err != nil {
				return hostView{}, err
			}
			if fl.Samples >= 2 {
				mbps := fl.Mbps
				v.Iperf3.FloorMbps, v.Iperf3.Samples = &mbps, fl.Samples
				v.Iperf3.FloorWindowS = int(now.Sub(fl.Oldest) / time.Second)
			}
		}
	}
	if err := s.fillHostFacts(ctx, &v, now); err != nil {
		return hostView{}, err
	}
	if s.Relay != nil {
		notEnrolled := !excluded && s.relayNotApplicable(h)
		if o, ok := s.Relay.Observation(h.Hid); ok && !notEnrolled {
			at := o.ObservedAt.UTC()
			v.Relay = &relayView{State: relayStateOK, Revision: o.Revision, ObservedAt: &at, Error: o.Error}
			if o.Error != "" {
				v.Relay.State = relayStateErr
			}
			if o.Revision != "" {
				m := o.Modified
				v.Relay.Modified = &m
			}
		} else if notEnrolled {
			v.Relay = &relayView{State: relayStateNA, Reason: "not_enrolled"}
		}
	}
	for _, se := range sessions {
		v.Sessions = append(v.Sessions, sessionView{
			SessionID: se.SessionID, Name: se.Name, NameSource: se.NameSource, Tool: se.Tool,
			Kind: se.Kind, Status: se.Status, Cwd: se.Cwd, Pid: se.Pid, Tmux: se.Tmux,
			JobID: se.JobID, Inbox: inboxEnum(se.Inbox), SeenAt: se.SeenAt,
		})
		if v.SessionsObservedAt == nil || se.SeenAt.After(*v.SessionsObservedAt) {
			t := se.SeenAt
			v.SessionsObservedAt = &t
		}
	}
	return v, nil
}

// deployRef is the newest commit among the hosts whose deploy reading is fresh
// and observed: its commit time and every sha seen at that time.
type deployRef struct {
	at   *time.Time
	shas map[string]bool
}

func deployFresh(d *model.DeployObservation, now time.Time) bool {
	return d != nil && d.State == "observed" && now.Sub(d.ObservedAt) <= deployFreshFor
}

func newestDeploy(snaps []model.HostSnapshot, now time.Time) deployRef {
	ref := deployRef{shas: map[string]bool{}}
	for _, sn := range snaps {
		d := sn.Host.Deploy
		if !deployFresh(d, now) || d.CommittedAt == nil {
			continue
		}
		switch {
		case ref.at == nil || d.CommittedAt.After(*ref.at):
			t := *d.CommittedAt
			ref.at, ref.shas = &t, map[string]bool{d.Sha: true}
		case d.CommittedAt.Equal(*ref.at):
			ref.shas[d.Sha] = true
		}
	}
	return ref
}

// deployFor renders one host. current: not older than the newest fresh commit
// (or the same sha as it); behind: committed earlier than it. A reading with no
// commit time is current only when its sha is the newest one, else unknown.
func deployFor(d *model.DeployObservation, ref deployRef, now time.Time) deployView {
	if d == nil {
		return deployView{State: "unknown", Reason: "never_reported"}
	}
	obs := d.ObservedAt.UTC()
	v := deployView{State: "unknown", Timer: d.Timer, ObservedAt: &obs}
	if d.LastTrigger != nil {
		t := d.LastTrigger.UTC()
		v.LastTrigger = &t
	}
	switch {
	case d.State != "observed":
		v.Reason = d.State // absent | error
		return v
	case now.Sub(d.ObservedAt) > deployFreshFor:
		v.Reason = "stale"
	}
	v.Sha = d.Sha
	if d.CommittedAt != nil {
		t := d.CommittedAt.UTC()
		v.CommittedAt = &t
	}
	if v.Reason == "stale" {
		return v
	}
	switch {
	case ref.shas[d.Sha]:
		v.State = "current"
	case d.CommittedAt == nil || ref.at == nil:
		v.Reason = "no_commit_time"
	case d.CommittedAt.Before(*ref.at):
		v.State = "behind"
	default:
		v.State = "current"
	}
	return v
}
