// Package model holds the controller's domain types and the Store contract
// that the store, api, place and controller packages share
// . It imports nothing but the wire
// types of the agent and probe so every other controller package can depend
// on it without cycles.
//
// Nothing here reads a secret value and nothing here touches an account seat:
// the controller places by host seat only.
package model

import (
	"context"
	"errors"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

// Wire schema versions served or consumed by /v1.
const (
	SchemaHosts     = "fleet.hosts.v1"
	SchemaSessions  = "fleet.sessions.v1"
	SchemaServices  = "fleet.services.v1"
	SchemaRun       = "fleet.run.v1"       // POST /v1/run body
	SchemaGang      = "fleet.gang.v1"      // POST /v1/gang body and reply
	SchemaPlacement = "fleet.placement.v1" // POST /v1/run reply and GET /v1/placements/{id}
)

// Host tags (fleet_hosts.tag CHECK).
const (
	TagAgentHost = "agent-host"
	TagMobile    = "mobile"
	TagSvc       = "svc"
	TagWSL       = "wsl"
	TagUnknown   = "unknown"
)

// Host states (fleet_hosts.state CHECK). Only Active is placeable.
const (
	HostUnverified = "unverified"
	HostActive     = "active"
	HostDraining   = "draining"
	HostMobile     = "mobile"
	HostOffline    = "offline"
)

// Placement states (fleet_placements.state CHECK).
const (
	PlQueued       = "QUEUED"
	PlReserved     = "RESERVED"
	PlLaunching    = "LAUNCHING"
	PlRunning      = "RUNNING"
	PlStartUnknown = "START_UNKNOWN"
	PlExited       = "EXITED"
	PlFailed       = "FAILED"
	PlPreempted    = "PREEMPTED"
	PlCancelled    = "CANCELLED"
)

// Timing constants.
const (
	LeaseTTL          = 90 * time.Second  // fleet_host_leases.ttl_s default
	HostOfflineAfter  = 90 * time.Second  // no heartbeat for this long: state=offline
	LabelsFreshFor    = 180 * time.Second // 3 probe cycles
	SessionsStaleOver = 60 * time.Second  // rows marked stale, never deleted
	ReceiptMaxAge     = 7 * 24 * time.Hour
	DefaultBudgetUSD  = 10.0
	LongRunPrefersOn  = 4 * time.Hour // a request estimated over this prefers host=alwayson
)

// Sentinel errors every implementation returns for these conditions so the
// api layer can map them to status codes without string matching.
var (
	ErrNotFound    = errors.New("not found")
	ErrNoSeat      = errors.New("no free seat")
	ErrEpochFenced = errors.New("epoch fenced")
	ErrConflict    = errors.New("conflict")
	ErrBadState    = errors.New("bad state transition")
)

// RegistryHost is what the controller reads from registry/hosts.yaml
// (read-only; verification and labels never come from there). The first four
// fields seed fleet_hosts; Aliases, OwnerClass, Scope and ContentClasses are
// read only for the placement exclusion (internal/controller/exclude),
// which may add exclusions from them but never removes one.
type RegistryHost struct {
	Hid            string
	RegistryName   string
	SSHAlias       string
	Platform       string
	Aliases        []string
	Person         string
	Tier           string
	OwnerClass     string
	Scope          string
	ContentClasses []string
	Transports     []string
}

// Host is one fleet_hosts row.
type Host struct {
	Hid           string     `json:"hid"`
	RegistryName  string     `json:"registry_name"`
	SSHAlias      string     `json:"ssh_alias"`
	TailnetIP     string     `json:"tailnet_ip,omitempty"`
	LanIP         string     `json:"lan_ip,omitempty"`
	Site          string     `json:"site,omitempty"`
	MagicDNS      string     `json:"magicdns,omitempty"`
	Tag           string     `json:"tag"`
	State         string     `json:"state"`
	VerifiedAt    *time.Time `json:"verified_at"`
	VerifyDigest  string     `json:"verify_digest,omitempty"`
	AgentVersion  string     `json:"agent_version,omitempty"`
	LastHeartbeat *time.Time `json:"heartbeat_at"`
	StateSince    time.Time  `json:"state_since"`
	StateReason   string     `json:"state_reason"`
	// QuietDrain is true for a draining host whose operator asked for no drain
	// messages (POST .../drain with "notify": false). The zero value is the
	// default: sessions are told. Persisted as fleet_hosts.state_notify (0 when
	// quiet); every other state transition resets it.
	QuietDrain bool `json:"-"`
	// Iperf3 is the newest observed iperf3 sample from this host to its ping
	// peer, nil when none was ever stored.
	Iperf3 *Iperf3Sample `json:"iperf3,omitempty"`
	// Deploy is the newest fleet scripts deploy-checkout observation the host
	// reported (probe facts deploy.*); nil when the host never reported one.
	Deploy *DeployObservation `json:"deploy,omitempty"`
}

// DeployObservation is one stored deploy-checkout reading. State is the
// probe's own: observed (Sha is set), absent or error. CommittedAt is nil when
// git could not tell; Timer is active|inactive|absent|unknown; ObservedAt is
// when the host took the reading, not when the controller stored it.
type DeployObservation struct {
	State       string     `json:"state"`
	Sha         string     `json:"sha,omitempty"`
	CommittedAt *time.Time `json:"committed_at,omitempty"`
	Timer       string     `json:"timer,omitempty"`
	LastTrigger *time.Time `json:"last_trigger,omitempty"`
	ObservedAt  time.Time  `json:"observed_at"`
}

// Iperf3Sample is one stored bandwidth measurement: Hid -> Peer, megabits per
// second, at the time of the live run.
type Iperf3Sample struct {
	Peer string    `json:"peer"`
	Mbps float64   `json:"mbps"`
	At   time.Time `json:"at"`
	// PrevMbps/PrevAt is the sample this one replaced on the same peer; nil
	// when there was none or the peer changed.
	PrevMbps *float64   `json:"prev_mbps,omitempty"`
	PrevAt   *time.Time `json:"prev_at,omitempty"`
}

// Label is one fleet_host_labels row (one per axis; replaced per probe).
type Label struct {
	Axis        string    `json:"axis"`
	Value       string    `json:"value"`
	ObservedAt  time.Time `json:"observed_at"`
	ProbeDigest string    `json:"probe_digest"`
}

// Seat is one fleet_host_seats row.
type Seat struct {
	Hid         string    `json:"hid"`
	SlotIndex   int       `json:"slot_index"`
	ClassSet    string    `json:"class_set"`
	PublishedAt time.Time `json:"published_at"`
	Retired     bool      `json:"retired"`
}

// Lease is one fleet_host_leases row.
type Lease struct {
	Hid           string    `json:"hid"`
	SlotIndex     int       `json:"slot_index"`
	PlacementID   string    `json:"placement_id"`
	Epoch         int64     `json:"epoch"`
	Holder        string    `json:"holder"`
	Unit          string    `json:"unit"`
	AcquiredAt    time.Time `json:"acquired_at"`
	HeartbeatAt   time.Time `json:"heartbeat_at"`
	TTL           time.Duration
	ReleasedAt    *time.Time `json:"released_at"`
	ReleaseReason string     `json:"release_reason,omitempty"`
}

// Expired reports whether the lease has passed heartbeat_at + ttl at now.
func (l Lease) Expired(now time.Time) bool {
	return l.ReleasedAt == nil && now.After(l.HeartbeatAt.Add(l.TTL))
}

// Request is the POST /v1/run body (schema fleet.run.v1) and the
// fleet_placements.request_json content. Classes map an axis (cpu, mem, gpu,
// host, net, st) to the required label value; for st the value may list
// several classes separated by commas and every one must be present on the
// host. A gpu value "cuda:>=10" means cuda with at least 10 GiB. An empty
// map matches any host.
type Request struct {
	SpendBinding *accounting.Binding `json:"spend_binding,omitempty"`
	ArtifactURL  *string             `json:"artifact_url,omitempty"`
	Schema       string              `json:"schema"`
	Kind         string              `json:"kind"` // agent | job
	Classes      map[string]string   `json:"classes,omitempty"`
	// Profile names a workload row (place.Profiles: interactive, marathon,
	// codex-loop, gate, inference, preprocess, backup). The controller expands
	// it into Classes, Forbid and Preemptible before placing.
	Profile string `json:"profile,omitempty"`
	// Forbid maps an axis to a class a host must NOT have (MatchClass syntax).
	// A host with no known label on a forbidden axis is rejected: absence of
	// the label is not evidence the class is absent.
	Forbid map[string]string `json:"forbid,omitempty"`
	// Preemptible marks work an agent request may preempt; nil = not stated
	// (a profile fills it in).
	Preemptible     *bool             `json:"preemptible,omitempty"`
	DurationEst     time.Duration     `json:"duration_estimate,omitempty"`
	MemoryMaxBytes  int64             `json:"memory_max_bytes,omitempty"`
	MemoryHighBytes int64             `json:"memory_high_bytes,omitempty"`
	TasksMax        int               `json:"tasks_max,omitempty"`
	BudgetUSD       float64           `json:"budget_usd,omitempty"`
	Cmd             []string          `json:"cmd"`
	Cwd             string            `json:"cwd,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	Holder          string            `json:"holder"`              // requester identity (host/session that called fleet_run)
	LockRepo        string            `json:"lock_repo,omitempty"` // a gate job carrying lock:repo:<name>
	// GateRepo and GateHead (job only, both or neither) run cmd in a
	// throwaway clone of GateRepo (a path on the placed host) checked out at
	// GateHead, and leave an hg-land --local-gate log (head=<sha> ... rc=<n>)
	// whose path the exit receipt carries (GET /v1/placements/{id} "gate").
	GateRepo string `json:"gate_repo,omitempty"`
	GateHead string `json:"gate_head,omitempty"`
	// Scope names the paths this work will write (model/scope.go). An
	// overlap with a scope another holder's placement holds refuses the
	// request (409, or QUEUED under max_wait_s) naming that placement.
	Scope     []string `json:"scope,omitempty"`
	PreferHid string   `json:"prefer_hid,omitempty"`
	DryRun    bool     `json:"dry_run,omitempty"` // the launch runs with --dry-run: argv built, nothing executed
	// MaxWaitS opts the request into queued admission:
	// a transient miss keeps the placement QUEUED for up to this many seconds
	// instead of failing at once. 0 (absent) is today's immediate behaviour.
	MaxWaitS int `json:"max_wait_s,omitempty"`
	// NotBefore, with MaxWaitS, is the earliest instant an attempt may be made.
	NotBefore *time.Time `json:"not_before,omitempty"`
	// MaxRuntimeS is a job's declared runtime ceiling in seconds: the
	// agent stops the job's scope at it (RuntimeMaxSec), and a maintenance
	// window refuses the job only when it starts within this runtime plus
	// MaintenanceBackfillMargin (bounded backfill). Jobs only; 0 = the scope
	// backstop of 12h30m.
	MaxRuntimeS int `json:"max_runtime_s,omitempty"`
	// Gang and GangMember are set by the controller on the members of a
	// POST /v1/gang request, never by a client: the gang id every member shares
	// and the member's index in the request (0 is the orchestrator, launched
	// last). POST /v1/run refuses a body that carries either.
	Gang       string `json:"gang,omitempty"`
	GangMember int    `json:"gang_member,omitempty"`
	// Priority is 0..100, default 0. With FCP_PREEMPT=1 a queued request
	// may preempt a running preemptible job whose priority is at least
	// PreemptPriorityGap lower.
	Priority int `json:"priority,omitempty"`
	// RequeueOf is set by the controller on the placement that requeues a
	// preempted job: the id of the placement it replaces. Never set by a client.
	RequeueOf string `json:"requeue_of,omitempty"`
	// Tool names the agent CLI the work runs: claude, codex, agy or
	// cline. With an empty cmd the controller builds cmd from the tool's launch
	// profile (place.ToolProfiles, fleet defaults); with a cmd, cmd[0] must be
	// the tool. Either way placement requires the host's tool facts to show
	// the tool present (and headless, for a prompt or a job).
	Tool string `json:"tool,omitempty"`
	// Prompt, with Tool and no cmd, runs the tool headless on this prompt
	// (claude -p, codex exec, agy -p, cline -y).
	Prompt string `json:"prompt,omitempty"`
}

// Preemption policy constants.
const (
	MaxPriority        = 100
	PreemptPriorityGap = 10               // a victim's priority is at most the requester's minus this
	PreemptExemption   = 10 * time.Minute // a job younger than this is never preempted
	PreemptGraceS      = 60               // the stop ladder grace a preemption uses
	PreemptRequeueWait = 3600             // max_wait_s of a requeued victim that had none
)

// GangSeat is one member of an all-or-nothing seat reservation: the
// host the gang decision chose and the placement, holder and unit the lease
// is written for.
type GangSeat struct {
	Hid, PlacementID, Holder, Unit string
}

// Candidate is one host's eligibility verdict inside a Decision (every
// rejected host is recorded with its reasons).
type Candidate struct {
	Hid       string   `json:"hid"`
	Eligible  bool     `json:"eligible"`
	Reasons   []string `json:"reasons,omitempty"` // why not eligible; empty when eligible
	SeatsFree int      `json:"seats_free"`
	Load1     float64  `json:"load1"`
	NProc     int      `json:"nproc"`
	// CPUSomeAvg60 is the host's cpu PSI some-avg60 at its last heartbeat;
	// absent when the agent did not report it.
	CPUSomeAvg60 *float64 `json:"cpu_some_avg60,omitempty"`
	AlwaysOn     bool     `json:"alwayson"`
	// ReceiptWaiver is set when the host's verify receipt was admitted by
	// the S6-only policy rather than a PASS verdict.
	ReceiptWaiver string `json:"receipt_waiver,omitempty"`
	// Cause is the rejection class of the first failing check, in check
	// order (excluded, state, receipt, tag, labels, heartbeat, class,
	// seats); empty when eligible. It feeds fleet_placement_rejections_total.
	Cause string `json:"cause,omitempty"`
	// LiveSessions and SessionCap are recorded only while a per-CPU session
	// cap is configured. SessionsUnknown says the cap could not be
	// checked (stale session list or unknown nproc); that is not a rejection.
	LiveSessions    *int `json:"live_sessions,omitempty"`
	SessionCap      int  `json:"session_cap,omitempty"`
	SessionsUnknown bool `json:"sessions_unknown,omitempty"`
}

// Decision is fleet_placements.decision_json.
type Decision struct {
	At         time.Time   `json:"at"`
	Candidates []Candidate `json:"candidates"`
	Chosen     string      `json:"chosen,omitempty"` // hid; empty when nothing was eligible
	Reason     string      `json:"reason"`           // the rank rule that chose, or why none
}

// QueueBlock is the wait-queue record of a placement that opted in with
// max_wait_s (fleet_placements.queue_json). A placement waiting in the queue is
// QUEUED with an empty decision.chosen, so it holds no seat and no lock:repo.
type QueueBlock struct {
	EnqueuedAt    time.Time  `json:"enqueued_at"`
	Deadline      time.Time  `json:"deadline"`
	NotBefore     *time.Time `json:"not_before,omitempty"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt time.Time  `json:"next_attempt_at"`
	LastReason    string     `json:"last_reason,omitempty"`
	// EndedReason is set when the queue ended the placement: queue_timeout,
	// queue_retry_cap or cancelled.
	EndedReason string `json:"ended_reason,omitempty"`
	// Preempting is the placement this queued request is preempting: one
	// victim at a time, until that victim is terminal.
	Preempting string `json:"preempting,omitempty"`
}

// Stop states (fleet_placements.stop_json). The
// first four are in flight; CONFIRMED and UNKNOWN end one stop.
const (
	StopRequested = "REQUESTED"
	StopSignaled  = "SIGNALED"
	StopGrace     = "GRACE"
	StopKilled    = "KILLED"
	StopConfirmed = "CONFIRMED"
	StopUnknown   = "UNKNOWN"
)

// Stop modes: the ladder ran on the host, or the host agent is a v1 binary and
// the stop was a plain systemctl stop confirmed by a read of its units.
const (
	StopModeLadder     = "ladder"
	StopModeV1Fallback = "v1-fallback"
)

// StopStep is one recorded rung of a stop.
type StopStep struct {
	Step   string    `json:"step"`
	At     time.Time `json:"at"`
	Detail string    `json:"detail,omitempty"`
}

// StopBlock is the stop record of a placement (fleet_placements.stop_json,
// nullable). A stop is in flight from REQUESTED until CONFIRMED or UNKNOWN, and
// only while its deadline (the ladder's context bound) has not passed: a
// controller that died mid-ladder must not wedge the placement.
type StopBlock struct {
	State       string     `json:"state"`
	GraceS      int        `json:"grace_s"`
	Reason      string     `json:"reason,omitempty"`
	RequestedBy string     `json:"requested_by,omitempty"`
	RequestedAt time.Time  `json:"requested_at"`
	DeadlineAt  time.Time  `json:"deadline_at"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	Mode        string     `json:"mode,omitempty"`
	Steps       []StopStep `json:"steps"`
	// PreemptedBy is the queued placement this stop preempts for; a
	// CONFIRMED stop then ends the placement PREEMPTED and requeues it.
	PreemptedBy string `json:"preempted_by,omitempty"`
}

// InFlight reports whether the stop is still running at now.
func (b StopBlock) InFlight(now time.Time) bool {
	switch b.State {
	case StopRequested, StopSignaled, StopGrace, StopKilled:
		return now.Before(b.DeadlineAt)
	}
	return false
}

// Placement is one fleet_placements row with its lease, when any.
type Placement struct {
	PlacementID  string              `json:"placement_id"`
	Kind         string              `json:"kind"`
	Request      Request             `json:"request"`
	Hid          string              `json:"hid,omitempty"`
	SlotIndex    *int                `json:"slot_index,omitempty"`
	Unit         string              `json:"unit,omitempty"`
	AccountRunID string              `json:"account_run_id,omitempty"`
	State        string              `json:"state"`
	Decision     Decision            `json:"decision"`
	CreatedAt    time.Time           `json:"created_at"`
	StartedAt    *time.Time          `json:"started_at,omitempty"`
	EndedAt      *time.Time          `json:"ended_at,omitempty"`
	ExitCode     *int                `json:"exit_code,omitempty"`
	Launch       *agent.LaunchResult `json:"launch,omitempty"`      // the agent's reply, for the evidence log
	Queue        *QueueBlock         `json:"queue,omitempty"`       // set only for a request that sent max_wait_s
	Stop         *StopBlock          `json:"stop,omitempty"`        // set only once POST /v1/placements/{id}/stop was accepted
	DeadlineAt   *time.Time          `json:"deadline_at,omitempty"` // a renewed session deadline; nil = started_at + 12 h
	EndReason    string              `json:"end_reason,omitempty"`  // why it ended (max_runtime, exited, signal:SIGHUP, stopped, unit_absent ...); empty while running
}

// Session is one row written by fleet-mesh (fleet.sessions.v1).
type Session struct {
	SessionID  string    `json:"session_id"`
	Name       string    `json:"name,omitempty"`
	NameSource string    `json:"name_source,omitempty"`
	Tool       string    `json:"tool"` // claude | codex
	Kind       string    `json:"kind,omitempty"`
	Status     string    `json:"status,omitempty"`
	Cwd        string    `json:"cwd,omitempty"`
	Pid        int       `json:"pid,omitempty"`
	ProcStart  string    `json:"proc_start,omitempty"`
	Tmux       string    `json:"tmux,omitempty"`
	JobID      string    `json:"job_id,omitempty"`
	Inbox      string    `json:"inbox"` // uds | tmux | none; never a socket path
	SeenAt     time.Time `json:"seen_at"`
}

// SessionsBody is the PUT /v1/hosts/{hid}/sessions body.
type SessionsBody struct {
	Schema     string    `json:"schema"`
	Host       string    `json:"host"`
	ObservedAt time.Time `json:"observed_at"`
	Sessions   []Session `json:"sessions"`
	Skipped    []struct {
		Source string `json:"source"`
		Reason string `json:"reason"`
	} `json:"skipped"`
	Errors []string `json:"errors"`
}

// Pressure is a host's PSI "some" averages as its agent last reported them.
// A nil field was not read (older agent, kernel without PSI); it is never 0.
type Pressure struct {
	CPUSomeAvg10 *float64
	CPUSomeAvg60 *float64
	MemSomeAvg10 *float64
	IOSomeAvg10  *float64
}

// Host-pressure limits, the same two the fleet's off-host lane picker uses: a
// host at or above either is saturated (hooks time out before memory runs
// short), so nothing new is placed there.
const (
	PressureMaxLoadPerCPU = 2.0  // load1 / nproc
	PressureMaxCPUAvg60   = 25.0 // cpu PSI some avg60, percent
)

// LoadPerCPU is load1/nproc; ok is false when nproc is unknown.
func LoadPerCPU(load1 float64, nproc int) (float64, bool) {
	if nproc <= 0 || load1 != load1 || load1 < 0 {
		return 0, false
	}
	return load1 / float64(nproc), true
}

// HostSnapshot is everything placement needs about one host, read in one
// store call so a decision rests on one consistent view.
type HostSnapshot struct {
	Host       Host
	Labels     map[string]Label // by axis
	Seats      []Seat
	Leases     []Lease // unreleased only
	Load1      float64
	NProc      int
	Pressure   Pressure // PSI as of the last heartbeat; nil fields were not read
	SeatsTotal int      // probe seat count at last publish (probe.Seats.Count as published)
	SeatsFree  int      // non-retired seats without a lease or an unresolved launch fence
	// LiveSessions is the host's live session count from its last fresh
	// session list; nil when the list is stale, absent or unreadable. The
	// placement path fills it (Store.Snapshots does not).
	LiveSessions *int
	// Maintenance is the host's earliest open maintenance window that still
	// blocks a placement; nil when none. The placement path fills it.
	Maintenance *MaintenanceWindow
	// Tools is the host's tool row (toolcaps.go); nil when the host never
	// reported one or the store keeps none. The placement path fills it.
	Tools *ToolCaps
}

// HaltRecord is the fleet HALT: while Active, POST /v1/run places
// nothing. Running work, heartbeats, drains and reads are untouched.
type HaltRecord struct {
	Reason    string     `json:"reason"`
	RaisedBy  string     `json:"raised_by"`
	RaisedAt  time.Time  `json:"raised_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	ClearedAt *time.Time `json:"cleared_at,omitempty"`
	ClearedBy string     `json:"cleared_by,omitempty"`
}

// Active says the HALT is in force at now: raised, not cleared, not expired.
func (h *HaltRecord) Active(now time.Time) bool {
	return h != nil && h.ClearedAt == nil && now.Before(h.ExpiresAt)
}

// RenewOutcome is the controller's verdict on one heartbeat unit.
type RenewOutcome struct {
	Unit        string `json:"unit"`
	PlacementID string `json:"placement_id,omitempty"`
	Verdict     string `json:"verdict"` // renewed | denied | orphan | foreign | ignored
	Reason      string `json:"reason,omitempty"`
}

// RenewResult summarises one heartbeat.
type RenewResult struct {
	JobExitAcknowledged []string `json:"job_exit_acknowledged,omitempty"`
	// JobExitRefused: acknowledged receipts the store refused for good
	// (conflicting replay, unknown placement); recorded nothing.
	JobExitRefused []string       `json:"job_exit_refused,omitempty"`
	Hid            string         `json:"hid"`
	At             time.Time      `json:"at"`
	Outcomes       []RenewOutcome `json:"outcomes"`
	// Absent are leases on the host whose unit the heartbeat did not list:
	// held leases, plus expired leases whose placement is still RUNNING.
	// The controller decides what to do with them.
	Absent []Lease `json:"absent,omitempty"`
}

// LedgerRow is one ledger table row. Every field
// beyond PlacementID, Kind, Hid and Unit is nullable: a pointer or zero means
// unknown, and cost_usd is a stored total that readers never recompute.
type LedgerRow struct {
	ArtifactURL       *string    `json:"artifact_url"`
	ModelSpendSource  *string    `json:"model_spend_source"`
	ProviderSessionID *string    `json:"provider_session_id"`
	PlacementID       string     `json:"placement_id"`
	Kind              string     `json:"kind"`
	Hid               string     `json:"hid"`
	Unit              string     `json:"unit"`
	AccountSlot       *string    `json:"account_slot"`
	StartedAt         *time.Time `json:"started_at"`
	EndedAt           *time.Time `json:"ended_at"`
	ExitCode          *int       `json:"exit_code"`
	CPUSeconds        *float64   `json:"cpu_s"`
	PeakRSSBytes      *int64     `json:"peak_rss_bytes"`
	IOBytes           *int64     `json:"io_bytes"`
	HostRateUSDH      *float64   `json:"host_rate_usd_h"`
	ModelSpendUSD     *float64   `json:"model_spend_usd"`
	CostUSD           *float64   `json:"cost_usd"`
	CPUClass          *string    `json:"cpu_class"`
	MemClass          *string    `json:"mem_class"`
	GPUClass          *string    `json:"gpu_class"`
	HostClass         *string    `json:"host_class"`
	NetClass          *string    `json:"net_class"`
	Requester         *string    `json:"requester"`
	BudgetUSD         *float64   `json:"budget_usd"`
	Preempted         bool       `json:"preempted"`
	PreemptedBy       *string    `json:"preempted_by"`
	StClasses         []string   `json:"st_classes"` // stored as JSON array text
}

// Store is the single-writer SQLite store. Every method is safe for
// concurrent callers inside one process; the implementation serialises
// writes. Times are passed in by the caller so tests pin the clock.
type Store interface {
	// Hosts.
	EnsureHost(ctx context.Context, rh RegistryHost, now time.Time) error // insert as unverified/unknown if absent; never downgrades an existing row
	SetVerification(ctx context.Context, hid string, verifiedAt *time.Time, digest string, now time.Time) error
	SetHostState(ctx context.Context, hid, state, reason string, now time.Time) error // also resets the quiet-drain flag
	// SetHostDrain drains an active host (state draining, state_since=now, reason) with the
	// quiet flag from notify (nil = notify). On a host already draining it changes only the
	// quiet flag, and only when notify is non-nil: state_since and the reason stay.
	SetHostDrain(ctx context.Context, hid, reason string, notify *bool, now time.Time) error
	ApplyHostReport(ctx context.Context, rep agent.HostReport, now time.Time) error // tag, labels (replace per axis), seats (republish; shrink retires leased seats beyond count), magicdns/ip when present in facts
	Host(ctx context.Context, hid string) (Host, error)
	Snapshot(ctx context.Context, hid string) (HostSnapshot, error)
	Snapshots(ctx context.Context) ([]HostSnapshot, error)

	// Leases and placements.
	CreatePlacement(ctx context.Context, p Placement) error                                           // state QUEUED or RESERVED as given
	Acquire(ctx context.Context, hid, placementID, holder, unit string, now time.Time) (Lease, error) // one BEGIN IMMEDIATE: lowest free slot, epoch=max+1, placement -> RESERVED with hid/slot/unit; ErrNoSeat when none
	Renew(ctx context.Context, hb agent.Heartbeat, now time.Time) (RenewResult, error)                // renews leases whose (hid, unit) match an active, non-foreign unit; records host heartbeat; never releases
	Expire(ctx context.Context, now time.Time) ([]Lease, error)                                       // releases leases past heartbeat_at+ttl with reason "expired"; frees seats only; placements untouched
	Release(ctx context.Context, placementID, reason string, exitCode *int, now time.Time) error      // releases the lease and ends the placement (EXITED, FAILED, PREEMPTED or CANCELLED by reason)
	SetPlacementState(ctx context.Context, placementID, state string, now time.Time, launch *agent.LaunchResult) error
	Placement(ctx context.Context, placementID string) (Placement, error)
	Placements(ctx context.Context, states []string, limit int) ([]Placement, error)
	MarkOffline(ctx context.Context, now time.Time) ([]string, error) // hosts with no heartbeat for HostOfflineAfter -> offline; returns hids changed

	// Sessions (fleet-mesh).
	ReplaceSessions(ctx context.Context, hid string, body SessionsBody, now time.Time) error
	Sessions(ctx context.Context, hid string, now time.Time) ([]Session, bool, error) // rows, stale

	// Ledger.
	RecordProviderSpend(context.Context, string, accounting.Report, time.Time) error
	RecordJobExit(context.Context, string, accounting.ExitReceipt, *HostSnapshot, time.Time) error
	AccountingMetrics(context.Context, time.Time) (accounting.Metrics, error)
	InsertLedger(ctx context.Context, row LedgerRow) error
	RecordUsage(ctx context.Context, hid string, usage []agent.FinalUsage) error // fill unknown counters for terminal placements on this host only
	Ledger(ctx context.Context, limit int) ([]LedgerRow, error)

	Close() error
}

// Iperf3FloorStat is the rolling floor of one path hid -> peer: the lowest
// mbps over Samples rows, the oldest of which was taken at Oldest. A floor
// built from few or young samples is thin; readers decide what that means.
type Iperf3FloorStat struct {
	Mbps    float64
	Samples int
	Oldest  time.Time
}

// Iperf3FloorReader is an optional Store capability: the Iperf3FloorStat of
// the path hid -> peer over the accounting.Iperf3FloorWindow ending at now
// (zero Samples when there is none). The API asserts for it, so a Store
// without it simply renders no floor.
type Iperf3FloorReader interface {
	Iperf3Floor(ctx context.Context, hid, peer string, now time.Time) (Iperf3FloorStat, error)
}

// Launcher runs fleet-host-agent on a host (ssh <alias> -- fleet-host-agent
// launch, spec on stdin) and returns the agent's reply. A transport failure
// after the command may have started is reported as a LaunchResult with
// State "unknown" so the placement becomes START_UNKNOWN, never relaunched.
type Launcher interface {
	Launch(ctx context.Context, h Host, spec agent.LaunchSpec) (agent.LaunchResult, error)
	Stop(ctx context.Context, h Host, kind, placementID string) error
}

// StopReply is what StopLadderLauncher returns: the agent's fleet.stop.v2
// result and how it was obtained (StopModeLadder or StopModeV1Fallback).
type StopReply struct {
	Mode   string
	Result agent.StopResult
}

// StopLadderLauncher is the optional Launcher capability behind
// POST /v1/placements/{id}/stop: run the confirmed-termination ladder on the
// host (grace bounded 5..600 s) and return what the host proved. An error means
// the outcome is unknown (transport, parse): the caller never settles on it.
type StopLadderLauncher interface {
	StopLadder(ctx context.Context, h Host, kind, placementID string, grace time.Duration) (StopReply, error)
}
