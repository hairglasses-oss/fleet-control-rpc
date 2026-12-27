package accounting

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// SessionSlots bounds the label vocabulary for the lifetime of the exporter,
// not merely the number of sessions in a single scrape. Identities are supplied
// by a separate authenticated JSON view, never Prometheus labels.
const SessionSlots = 64

type SeatMetric struct {
	CPU, Mem, GPU, Host, Net string
	Used, Total              int
	// Iperf3Mbps is the host's last observed iperf3 result to its ping peer,
	// set only when that test is under Iperf3FreshWindow old.
	Iperf3Mbps *float64
}

// Iperf3FreshWindow is how old a host's last observed iperf3 test may be and
// still count: two runs of the hourly cadence.
const Iperf3FreshWindow = 2 * time.Hour

// Iperf3FloorWindow is how far back a path's rolling floor looks: the lowest
// sample on the same host -> peer path in the last 24 h (/v1/hosts only; never
// a Prometheus label or series).
const Iperf3FloorWindow = 24 * time.Hour

// Iperf3BelowFloorMbps is the rate under which a fresh path's newest sample
// counts in fleet_iperf3_paths{state="below_floor"}: 50 Mbit/s.
const Iperf3BelowFloorMbps = 50.0

// Closed state vocabularies of the count-only host gauges. Every value is
// emitted on every scrape, zero included.
var (
	DeployStates     = strings.Fields("current behind unknown")
	RelayHostStates  = strings.Fields("ok error never not_applicable")
	Iperf3PathStates = strings.Fields("fresh stale below_floor")
	// HostStateNames is fleet_hosts.state (model.Host* constants).
	HostStateNames = strings.Fields("unverified active draining mobile offline")
	// HostClassNames is the host axis plus unknown (no observed host label).
	HostClassNames = strings.Fields("alwayson mobile unknown")
)

// HeartbeatStaleAfter is the heartbeat age at which a host counts in
// fleet_hosts_heartbeat_stale: the fleet standard alerts on "host offline over
// 5 min on alwayson". The controller's own offline sweep is separate.
const HeartbeatStaleAfter = 5 * time.Minute

// Notice ledger vocabulary (model/notices.go documents each state).
var (
	NoticeKinds  = []string{"drain", "completion"}
	NoticeStates = []string{"queued", "receiver_reported", "not_queued"}
)

// NoticeGaugeWindow is the window fleet_notices counts over.
const NoticeGaugeWindow = 24 * time.Hour

// HostCounts carries the count-only gauges fleet_hosts_deploy,
// fleet_relay_hosts, fleet_relay_revisions_distinct, fleet_iperf3_floor_mbps_min
// and fleet_iperf3_paths. Only counts and one rate cross this boundary: no
// host, path, peer or revision text, and the only label is a state from the
// vocabularies above.
type HostCounts struct {
	Deploy      map[string]int64 // by DeployStates
	RelayHosts  map[string]int64 // by RelayHostStates
	RelayRevs   int64            // distinct revisions among relays polled ok in the last 15 min
	Iperf3Floor *float64         // lowest floor_mbps over paths with >= 2 samples; nil = NaN
	Iperf3Paths map[string]int64 // by Iperf3PathStates; below_floor overlaps fresh
	// States counts non-excluded hosts by HostStateNames.
	States map[string]int64
	// HeartbeatStale counts non-excluded hosts that have heartbeated at least
	// once and whose last heartbeat is HeartbeatStaleAfter old or older, by
	// HostClassNames.
	HeartbeatStale map[string]int64
	// HeartbeatNever counts non-excluded agent-host-tagged hosts with no
	// heartbeat on record.
	HeartbeatNever int64
	// HeartbeatAgeMax is the oldest last-heartbeat age in seconds among
	// non-excluded heartbeating hosts, by HostClassNames; a class with no such
	// host is absent (never 0).
	HeartbeatAgeMax map[string]float64
	// DiskFreeRatioMin is the lowest free-space fraction over the mounts of
	// non-excluded hosts with a fresh resource report, by HostClassNames; a
	// class with no such host is absent (never 0).
	DiskFreeRatioMin map[string]float64
	// DiskLow counts those hosts with a mount under 10% free, by HostClassNames.
	DiskLow map[string]int64
	// DiskReporting counts those hosts (a fresh report with at least one mount),
	// by HostClassNames, so "no low disk" and "no disk facts" differ.
	DiskReporting map[string]int64
	// RTTReporting counts non-excluded hosts whose fresh resource report has an
	// RTT to their lan target (tailscale ping), by HostClassNames.
	RTTReporting map[string]int64
	// RTTMaxMs is the highest of those hosts' max pong RTT in ms, by
	// HostClassNames; a class with no such host is absent (never 0).
	RTTMaxMs map[string]float64
	// UptimeReporting counts non-excluded hosts with at least 60 completed
	// minutes of recorded heartbeat history in the 24 h window.
	UptimeReporting map[string]int64
	// UptimeBelowSLO counts those hosts whose 24 h heartbeat coverage is under
	// UptimeSLO, by HostClassNames.
	UptimeBelowSLO map[string]int64
	// UptimeRatioMin is the lowest 24 h coverage among them; absent when none.
	UptimeRatioMin map[string]float64
}

// UptimeSLO is the host.alwayson uptime target (the fleet standard
// "uptime SLO 99%"), read as the share of minutes with a heartbeat.
const UptimeSLO = 0.99

type SessionMetric struct {
	PlacementID  string   `json:"placement_id"`
	USDHour      *float64 `json:"usd_hour"`
	BudgetBreach bool     `json:"budget_breach"`
}
type Metrics struct {
	Seats           []SeatMetric
	Placements      map[string]int64
	LeaseExpiries   int64
	BudgetBreaches  int64
	UnknownCosts    int64
	Sessions        []SessionMetric // deterministic current/recent order from the store
	SessionsOmitted int64
	// Rejections counts rejected placement candidates by RejectionClasses
	// since the controller started (a process-local counter).
	Rejections map[string]int64
	// HostAuthDenials counts host-route writes the controller refused with 403
	// by HostAuthDenialReasons since it started (a process-local counter).
	HostAuthDenials map[string]int64
	// RelayPolls counts relay build polls by RelayPollOutcomes since the
	// controller started (a process-local counter).
	RelayPolls map[string]int64
	// Notices counts controller-sent notices of the last NoticeGaugeWindow by
	// [NoticeKinds, NoticeStates] (delivery ledger); nil omits the family
	// (a store without the ledger).
	Notices map[[2]string]int64
	// HeartbeatOutcomes counts heartbeat reconcile outcomes fleet-wide by
	// HeartbeatOutcomeVerdicts since the controller started (a process-local
	// counter; per-host counts are on GET /v1/fleet).
	HeartbeatOutcomes map[string]int64
	// DuplicatePlacements is the number of placement ids two or more hosts'
	// fresh heartbeats list right now; DuplicatePlacementsDetected counts the
	// distinct ids ever seen duplicated since the controller started.
	DuplicatePlacements         int
	DuplicatePlacementsDetected int64
	// GenerationChanges counts agent generation changes fleet-wide by
	// GenerationChangeKinds since the controller started (slice 3;
	// per-host detail on GET /v1/fleet hosts[].generation).
	GenerationChanges map[string]int64
	// SessionsPastDeadline is the number of RUNNING agent placements past
	// their soft session deadline right now; DeadlineStops counts the
	// controller's deadline stops by SessionDeadlineOutcomes since it started.
	SessionsPastDeadline int
	DeadlineStops        map[string]int64
	// Hosts holds the count-only host gauges; the controller fills it per scrape.
	Hosts HostCounts
}

// SessionDeadlineOutcomes is the closed outcome vocabulary of
// fleet_session_deadline_stops_total (a test keeps it equal to
// model.SessionDeadlineOutcomes).
var SessionDeadlineOutcomes = []string{"begun", "capped", "error"}

// RejectionClasses is the closed reason_class vocabulary of
// fleet_placement_rejections_total. A candidate counts once, under the class
// of its first failing check; "lock" counts a decision a lock:repo holder
// blocked; "quota" counts a marathon refused by the 70% seat cap;
// "scope" counts a request whose write scope overlapped another holder's;
// "maintenance" a host a maintenance window blocked; anything
// unrecognised is "other".
var RejectionClasses = strings.Fields("excluded state maintenance receipt tag labels heartbeat class seats lock quota scope other")

// HostAuthDenialReasons is the closed reason vocabulary of
// fleet_host_auth_denials_total: the check of the host-route write rule that
// refused the node. "untagged" (no tag:agent-host), "unknown_hid" (no host row
// for the path's hid), "name_mismatch" (the node's name is not the host's
// registry name, hid or alias: the node-5 FLEET_HID case), and
// "other" for anything new. No node name or hid is ever a label.
var HostAuthDenialReasons = strings.Fields("untagged unknown_hid name_mismatch other")

// RelayPollOutcomes is the closed outcome vocabulary of
// fleet_controller_relay_polls_total: "ok" plus the fixed Reason* constants of
// internal/controller/relayrev (a test there keeps the two in step). Any other
// outcome, including a per-status "http_NNN", counts as "other"; no host or
// remote text is ever a label.
var RelayPollOutcomes = strings.Fields("ok timeout unreachable no_address no_build_info bad_build_info read_error other")

// HeartbeatOutcomeVerdicts is the closed verdict vocabulary of
// fleet_heartbeat_outcomes_total and of GET /v1/fleet's per-host reconcile
// counts: Store.Renew's renewed, denied, orphan, foreign and ignored, the
// heartbeat handler's absent and released, and "other" for anything new.
// GenerationChangeKinds is the fixed kind label set of
// fleet_agent_generation_changes_total.
var GenerationChangeKinds = []string{"reboot", "agent_restart"}

var HeartbeatOutcomeVerdicts = strings.Fields("renewed denied orphan foreign ignored absent released other")

// NetClasses is the net axis vocabulary internal/probe/net.go publishes:
// lan (direct, every pong under 2 ms), direct, relay. Earlier the
// exporter allowed only "direct relay", so every lan host read as unknown.
const NetClasses = "lan direct relay"

func class(value, allowed string) string {
	for _, v := range strings.Fields(allowed) {
		if value == v {
			return v
		}
	}
	return "unknown"
}

// WritePrometheus emits a fixed metric/label vocabulary. No host, requester,
// command, session ID or provider text is ever emitted as a label.
func WritePrometheus(w io.Writer, m Metrics) error {
	var b strings.Builder
	metric := func(name, kind, help string) { fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind) }
	seats := map[string][2]int{}
	for _, s := range m.Seats {
		gpu := s.GPU
		if strings.HasPrefix(gpu, "cuda:") {
			gpu = "cuda"
		}
		labels := fmt.Sprintf(`cpu_class=%q,mem_class=%q,gpu_class=%q,host_class=%q,net_class=%q`, class(s.CPU, "low std perf"), class(s.Mem, "s m l xl"), class(gpu, "none cuda metal"), class(s.Host, "alwayson mobile"), class(s.Net, NetClasses))
		v := seats[labels]
		v[0] += s.Used
		v[1] += s.Total
		seats[labels] = v
	}
	keys := make([]string, 0, len(seats))
	for k := range seats {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, name := range []string{"fleet_seats_used", "fleet_seats_total"} {
		metric(name, "gauge", "Host seats grouped by bounded classes.")
		for _, k := range keys {
			fmt.Fprintf(&b, "%s{%s} %d\n", name, k, seats[k][i])
		}
	}
	// fleet_hosts counts enrolled hosts per (host_class, net_class), one Seats
	// row per host, so an alert can read "an alwayson host has been on a relay
	// path for 10 minutes" (the fleet standard, Network layer) without a host
	// label. Every pair is emitted, zero included, so absent never means 0.
	metric("fleet_hosts", "gauge", "Enrolled hosts by host and net class.")
	hosts := map[[2]string]int{}
	for _, s := range m.Seats {
		hosts[[2]string{class(s.Host, "alwayson mobile"), class(s.Net, NetClasses)}]++
	}
	for _, hc := range strings.Fields("alwayson mobile unknown") {
		for _, nc := range strings.Fields(NetClasses + " unknown") {
			fmt.Fprintf(&b, "fleet_hosts{host_class=%q,net_class=%q} %d\n", hc, nc, hosts[[2]string{hc, nc}])
		}
	}
	// Bandwidth by host class, never by host. fresh counts hosts with an
	// observed test under Iperf3FreshWindow old, every class emitted (zero
	// included). mbps_min is the lowest of those samples; a class with no
	// fresh sample is absent, never 0, so a stale fleet cannot read as slow.
	fresh, low := map[string]int{}, map[string]float64{}
	for _, s := range m.Seats {
		if s.Iperf3Mbps == nil || math.IsNaN(*s.Iperf3Mbps) || math.IsInf(*s.Iperf3Mbps, 0) || *s.Iperf3Mbps <= 0 {
			continue
		}
		hc := class(s.Host, "alwayson mobile")
		if v, ok := low[hc]; !ok || *s.Iperf3Mbps < v {
			low[hc] = *s.Iperf3Mbps
		}
		fresh[hc]++
	}
	metric("fleet_net_iperf3_fresh", "gauge", "Hosts whose last observed iperf3 test is under 2 h old, by host class.")
	for _, hc := range strings.Fields("alwayson mobile unknown") {
		fmt.Fprintf(&b, "fleet_net_iperf3_fresh{host_class=%q} %d\n", hc, fresh[hc])
	}
	metric("fleet_net_iperf3_mbps_min", "gauge", "Lowest fresh iperf3 Mbit/s to the ping peer by host class; absent when the class has no fresh sample.")
	for _, hc := range strings.Fields("alwayson mobile unknown") {
		if v, ok := low[hc]; ok {
			fmt.Fprintf(&b, "fleet_net_iperf3_mbps_min{host_class=%q} %.12g\n", hc, v)
		}
	}
	writeHostCounts(metric, &b, m.Hosts)
	metric("fleet_placements", "gauge", "Persisted placements by current state.")
	for _, state := range strings.Fields("QUEUED RESERVED LAUNCHING RUNNING START_UNKNOWN EXITED FAILED PREEMPTED CANCELLED") {
		fmt.Fprintf(&b, "fleet_placements{state=%q} %d\n", state, m.Placements[state])
	}
	metric("fleet_placement_rejections_total", "counter", "Rejected placement candidates by first failing check, since controller start.")
	for _, c := range RejectionClasses {
		fmt.Fprintf(&b, "fleet_placement_rejections_total{reason_class=%q} %d\n", c, m.Rejections[c])
	}
	metric("fleet_host_auth_denials_total", "counter", "Host-route writes (register, heartbeat, sessions, providers, spend) refused with 403 by failed check, since controller start.")
	for _, r := range HostAuthDenialReasons {
		fmt.Fprintf(&b, "fleet_host_auth_denials_total{reason=%q} %d\n", r, m.HostAuthDenials[r])
	}
	metric("fleet_controller_relay_polls_total", "counter", "Relay build polls by outcome, since controller start.")
	for _, o := range RelayPollOutcomes {
		fmt.Fprintf(&b, "fleet_controller_relay_polls_total{outcome=%q} %d\n", o, m.RelayPolls[o])
	}
	if m.Notices != nil {
		metric("fleet_notices", "gauge", "Controller-sent drain and completion notices of the last 24 h by kind and weakest proven state (queued | receiver_reported | not_queued); never delivered from a send.")
		for _, k := range NoticeKinds {
			for _, st := range NoticeStates {
				fmt.Fprintf(&b, "fleet_notices{kind=%q,state=%q} %d\n", k, st, m.Notices[[2]string{k, st}])
			}
		}
	}
	metric("fleet_heartbeat_outcomes_total", "counter", "Heartbeat reconcile outcomes by verdict, all hosts, since controller start.")
	for _, v := range HeartbeatOutcomeVerdicts {
		fmt.Fprintf(&b, "fleet_heartbeat_outcomes_total{verdict=%q} %d\n", v, m.HeartbeatOutcomes[v])
	}
	metric("fleet_duplicate_placements", "gauge", "Placement ids listed as live units by two or more hosts' fresh heartbeats.")
	fmt.Fprintf(&b, "fleet_duplicate_placements %d\n", m.DuplicatePlacements)
	metric("fleet_duplicate_placements_detected_total", "counter", "Distinct placement ids seen live on two or more hosts at once, since controller start.")
	fmt.Fprintf(&b, "fleet_duplicate_placements_detected_total %d\n", m.DuplicatePlacementsDetected)
	metric("fleet_agent_generation_changes_total", "counter", "Agent generation changes seen in heartbeats by kind (reboot, agent_restart), all hosts, since controller start.")
	for _, k := range GenerationChangeKinds {
		fmt.Fprintf(&b, "fleet_agent_generation_changes_total{kind=%q} %d\n", k, m.GenerationChanges[k])
	}
	metric("fleet_sessions_past_deadline", "gauge", "RUNNING agent placements past their soft session deadline (12 h unless renewed).")
	fmt.Fprintf(&b, "fleet_sessions_past_deadline %d\n", m.SessionsPastDeadline)
	metric("fleet_session_deadline_stops_total", "counter", "Controller session-deadline stops by outcome (begun, capped, error), since controller start; zero unless enforcement is on.")
	for _, o := range SessionDeadlineOutcomes {
		fmt.Fprintf(&b, "fleet_session_deadline_stops_total{outcome=%q} %d\n", o, m.DeadlineStops[o])
	}
	metric("fleet_lease_expiries_total", "counter", "Persisted lease expiries; expiry does not settle work.")
	fmt.Fprintf(&b, "fleet_lease_expiries_total %d\n", m.LeaseExpiries)
	metric("fleet_budget_breaches", "gauge", "Placements with known cost above twice their budget.")
	fmt.Fprintf(&b, "fleet_budget_breaches %d\n", m.BudgetBreaches)
	metric("fleet_cost_unknown", "gauge", "Placements whose full dollar cost is unknown.")
	fmt.Fprintf(&b, "fleet_cost_unknown %d\n", m.UnknownCosts)
	metric("fleet_session_usd_per_hour", "gauge", "Average known full cost per elapsed hour; NaN means unknown.")
	metric("fleet_session_cost_known", "gauge", "Whether a session slot has a known dollar rate.")
	metric("fleet_session_budget_breach", "gauge", "Known session cost exceeds twice its budget.")
	n := min(len(m.Sessions), SessionSlots)
	for i := 0; i < n; i++ {
		s := m.Sessions[i]
		known := 0
		value := "NaN"
		if s.USDHour != nil && validMoney(*s.USDHour) {
			known = 1
			value = fmt.Sprintf("%.12g", *s.USDHour)
		}
		breach := 0
		if s.BudgetBreach {
			breach = 1
		}
		fmt.Fprintf(&b, "fleet_session_usd_per_hour{session_slot=\"%d\"} %s\nfleet_session_cost_known{session_slot=\"%d\"} %d\nfleet_session_budget_breach{session_slot=\"%d\"} %d\n", i, value, i, known, i, breach)
	}
	metric("fleet_session_slots_omitted", "gauge", "Sessions outside the 64 current/recent export slots.")
	fmt.Fprintf(&b, "fleet_session_slots_omitted %d\n", m.SessionsOmitted+int64(len(m.Sessions)-n))
	_, err := io.WriteString(w, b.String())
	return err
}

// writeHostCounts emits the count-only host gauges. Every state of every
// closed vocabulary is written, zero included, so absent never means 0. The
// iperf3 floor is NaN when no path has two samples.
func writeHostCounts(metric func(name, kind, help string), b *strings.Builder, h HostCounts) {
	metric("fleet_hosts_deploy", "gauge", "Hosts by fleet scripts deploy freshness state, as /v1/hosts reports it.")
	for _, s := range DeployStates {
		fmt.Fprintf(b, "fleet_hosts_deploy{state=%q} %d\n", s, h.Deploy[s])
	}
	metric("fleet_relay_hosts", "gauge", "Non-excluded agent-hosts by last relay poll result: ok, error, never polled, or not_applicable (not in -relay-hosts, so no relay is expected).")
	for _, s := range RelayHostStates {
		fmt.Fprintf(b, "fleet_relay_hosts{state=%q} %d\n", s, h.RelayHosts[s])
	}
	metric("fleet_relay_revisions_distinct", "gauge", "Distinct relay revisions among relays polled ok within the last 15 min.")
	fmt.Fprintf(b, "fleet_relay_revisions_distinct %d\n", h.RelayRevs)
	metric("fleet_iperf3_floor_mbps_min", "gauge", "Lowest 24 h floor_mbps among iperf3 paths with at least 2 samples; NaN when there are none.")
	if h.Iperf3Floor != nil && validMoney(*h.Iperf3Floor) {
		fmt.Fprintf(b, "fleet_iperf3_floor_mbps_min %.12g\n", *h.Iperf3Floor)
	} else {
		b.WriteString("fleet_iperf3_floor_mbps_min NaN\n")
	}
	metric("fleet_iperf3_paths", "gauge", "iperf3 paths by state: fresh (sample under 2 h old), stale, below_floor (fresh and newest sample under 50 Mbit/s; overlaps fresh).")
	for _, s := range Iperf3PathStates {
		fmt.Fprintf(b, "fleet_iperf3_paths{state=%q} %d\n", s, h.Iperf3Paths[s])
	}
	metric("fleet_hosts_state", "gauge", "Non-excluded hosts by controller state (unverified, active, draining, mobile, offline).")
	for _, s := range HostStateNames {
		fmt.Fprintf(b, "fleet_hosts_state{state=%q} %d\n", s, h.States[s])
	}
	metric("fleet_hosts_heartbeat_stale", "gauge", "Non-excluded hosts whose last heartbeat is 300 s old or older, by host class; hosts that never heartbeated are not counted here.")
	for _, c := range HostClassNames {
		fmt.Fprintf(b, "fleet_hosts_heartbeat_stale{host_class=%q} %d\n", c, h.HeartbeatStale[c])
	}
	metric("fleet_hosts_heartbeat_never", "gauge", "Non-excluded agent-host-tagged hosts with no heartbeat on record.")
	fmt.Fprintf(b, "fleet_hosts_heartbeat_never %d\n", h.HeartbeatNever)
	metric("fleet_host_heartbeat_age_seconds_max", "gauge", "Oldest last-heartbeat age in seconds among non-excluded heartbeating hosts, by host class; absent when the class has none.")
	for _, c := range HostClassNames {
		if v, ok := h.HeartbeatAgeMax[c]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			fmt.Fprintf(b, "fleet_host_heartbeat_age_seconds_max{host_class=%q} %.12g\n", c, v)
		}
	}
	metric("fleet_hosts_disk_reporting", "gauge", "Non-excluded hosts with a disk report under 15 min old, by host class.")
	for _, c := range HostClassNames {
		fmt.Fprintf(b, "fleet_hosts_disk_reporting{host_class=%q} %d\n", c, h.DiskReporting[c])
	}
	metric("fleet_hosts_disk_low", "gauge", "Reporting hosts with a mount (/ or /data) under 10% free, by host class.")
	for _, c := range HostClassNames {
		fmt.Fprintf(b, "fleet_hosts_disk_low{host_class=%q} %d\n", c, h.DiskLow[c])
	}
	metric("fleet_host_disk_free_ratio_min", "gauge", "Lowest free-space fraction (statfs avail/size) over the mounts of reporting hosts, by host class; absent when the class has none.")
	for _, c := range HostClassNames {
		if v, ok := h.DiskFreeRatioMin[c]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			fmt.Fprintf(b, "fleet_host_disk_free_ratio_min{host_class=%q} %.12g\n", c, v)
		}
	}
	metric("fleet_hosts_rtt_reporting", "gauge", "Non-excluded hosts whose resource report under 15 min old carries a tailscale ping RTT to their lan target, by host class.")
	for _, c := range HostClassNames {
		fmt.Fprintf(b, "fleet_hosts_rtt_reporting{host_class=%q} %d\n", c, h.RTTReporting[c])
	}
	metric("fleet_host_rtt_ms_max", "gauge", "Highest max pong RTT in ms (one lan target per host, not a pairwise matrix) over reporting hosts, by host class; absent when the class has none.")
	for _, c := range HostClassNames {
		if v, ok := h.RTTMaxMs[c]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			fmt.Fprintf(b, "fleet_host_rtt_ms_max{host_class=%q} %.12g\n", c, v)
		}
	}
	metric("fleet_hosts_uptime_reporting", "gauge", "Non-excluded hosts with at least 60 completed minutes of heartbeat history in the last 24 h, by host class.")
	for _, c := range HostClassNames {
		fmt.Fprintf(b, "fleet_hosts_uptime_reporting{host_class=%q} %d\n", c, h.UptimeReporting[c])
	}
	metric("fleet_hosts_uptime_below_slo", "gauge", "Reporting hosts whose 24 h heartbeat-minute coverage is under the 99% SLO, by host class.")
	for _, c := range HostClassNames {
		fmt.Fprintf(b, "fleet_hosts_uptime_below_slo{host_class=%q} %d\n", c, h.UptimeBelowSLO[c])
	}
	metric("fleet_host_uptime_ratio_min", "gauge", "Lowest 24 h heartbeat-minute coverage over reporting hosts, by host class; absent when the class has none.")
	for _, c := range HostClassNames {
		if v, ok := h.UptimeRatioMin[c]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			fmt.Fprintf(b, "fleet_host_uptime_ratio_min{host_class=%q} %.12g\n", c, v)
		}
	}
}
