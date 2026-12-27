// Package discover enumerates the agent sessions on this host that fleet-mesh
// can deliver to: Claude Code sessions (inbox socket) and Codex CLI sessions
// (tmux pane). It reads only; nothing here opens a socket or types into a pane.
//
// Every field choice was measured against Claude Code 2.1.317.
package discover

import "time"

// Schema is the version string of a sessions report. It is what fleet-mesh
// PUTs to /v1/hosts/{hid}/sessions.
const Schema = "fleet.sessions.v1"

// Tool names.
const (
	ToolClaude = "claude"
	ToolCodex  = "codex"
	ToolAgy    = "agy"
)

// Inbox reachability. The raw socket path is deliberately not published
// : it is host-local and only the relay on that host
// needs it.
const (
	InboxUDS  = "uds"  // Claude inbox socket present and the registry pid is alive
	InboxTmux = "tmux" // Codex pane known; delivery is send-keys at the prompt
	InboxNone = "none" // seen, but nothing to deliver to
)

// Session is one row of the report.
type Session struct {
	MailboxEnabled bool   `json:"mailbox_enabled"`     // Explicit native-owner opt-in; terminal presence is not consent.
	ThreadID       string `json:"thread_id,omitempty"` // Native logical UUID when explicitly observed; never a PID alias.
	ParentThreadID string `json:"parent_thread_id,omitempty"`
	TargetWorker   string `json:"target_worker,omitempty"`
	IdentitySource string `json:"identity_source,omitempty"`
	ProcessID      string `json:"process_id,omitempty"`  // Host/PID/start identity, distinct from a logical session.
	SessionID      string `json:"session_id"`            // Claude: registry sessionId; Codex: "codex:<host>:<pid>:<starttime>"
	Name           string `json:"name"`                  // Claude: registry name (--name or auto); Codex: tmux session name or "codex-<pid>"
	NameSource     string `json:"name_source,omitempty"` // Claude registry nameSource ("user" for --name); Codex "tmux" or "pid"
	Tool           string `json:"tool"`                  // claude | codex
	Kind           string `json:"kind,omitempty"`        // Claude registry kind (interactive, bg, ...)
	Status         string `json:"status,omitempty"`      // Claude registry status (idle, busy, shell, ...) as last written
	Cwd            string `json:"cwd,omitempty"`
	PID            int    `json:"pid"`
	ProcStart      string `json:"proc_start,omitempty"` // /proc/<pid>/stat field 22, the registry's procStart
	Tmux           string `json:"tmux,omitempty"`       // Claude: registry tmux target; Codex: discovered pane target
	JobID          string `json:"job_id,omitempty"`     // Claude bg sessions: registry jobId
	Spare          bool   `json:"spare,omitempty"`      // only with include-hidden: unclaimed bg-spare pool row
	Parked         bool   `json:"parked,omitempty"`     // only with include-hidden: parkedJobId set
	Inbox          string `json:"inbox"`                // uds | tmux | none
	// Inbound is the session's derived crossSessionInbound (accept | hold |
	// refuse | unknown), InboundSource the settings layer that decided it
	// (managed | flag | user | project | local) and InboundReason why. They are
	// read from settings files and the session's --settings argument, never
	// from the session itself: a receiver on refuse drops a message silently.
	Inbound       string    `json:"inbound,omitempty"`
	InboundTarget string    `json:"inbound_target,omitempty"`
	InboundSource string    `json:"inbound_source,omitempty"`
	InboundReason string    `json:"inbound_reason,omitempty"`
	SeenAt        time.Time `json:"seen_at"`
	// Skipped is set only on rows the reporter keeps for diagnosis; a published
	// report carries no skipped rows (see Report.Skipped).
}

// Skipped records a registry or process row that was not published and why.
type Skipped struct {
	Source string `json:"source"` // registry file or /proc pid
	Reason string `json:"reason"`
}

// Report is what `fleet-mesh discover` prints and what the relay publishes.
type Report struct {
	Schema     string    `json:"schema"`
	Host       string    `json:"host"`
	ObservedAt time.Time `json:"observed_at"`
	Sessions   []Session `json:"sessions"`
	Skipped    []Skipped `json:"skipped,omitempty"`
	Errors     []string  `json:"errors,omitempty"`
}

// Local carries the per-host delivery detail the relay needs but never publishes.
type Local struct {
	Session
	SocketPath string // Claude inbox socket; empty for Codex
	PaneTarget string // tmux target for Codex; empty for Claude
}
