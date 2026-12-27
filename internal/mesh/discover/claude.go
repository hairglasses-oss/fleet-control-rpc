package discover

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// registryEntry is the subset of ~/.claude/sessions/<pid>.json that discovery
// reads. Field names were read off a live 2.1.317 registry row
// ; unknown fields are ignored.
type registryEntry struct {
	PID                 int    `json:"pid"`
	Name                string `json:"name"`
	NameSource          string `json:"nameSource"`
	Kind                string `json:"kind"`
	Status              string `json:"status"`
	SessionID           string `json:"sessionId"`
	MessagingSocketPath string `json:"messagingSocketPath"`
	Cwd                 string `json:"cwd"`
	Tmux                string `json:"tmux"`
	ProcStart           string `json:"procStart"`
	PeerProtocol        int    `json:"peerProtocol"`
	// Spare marks an unclaimed `claude bg-spare` pool process; ParkedJobID is
	// set on a session that was parked. Observed on a live registry: across its
	// rows, ListAgents hid exactly the rows with spare=true or a non-null
	// parkedJobId, and showed every other row. Discovery hides them by default.
	Spare       bool    `json:"spare"`
	ParkedJobID *string `json:"parkedJobId"`
	JobID       string  `json:"jobId"`
}

// ClaudeOptions configures the registry scan.
type ClaudeOptions struct {
	RegistryDir string // default: $HOME/.claude/sessions
	Proc        Proc   // default: /proc
	// IncludeHidden publishes spare-pool and parked rows too. Off by default
	// so the listing matches what ListAgents shows on the same host.
	IncludeHidden bool
	// ManagedSettings and UserSettings are the files the inbound derivation
	// reads. Defaults: DefaultManagedSettings, and settings.json beside the
	// registry dir.
	ManagedSettings string
	UserSettings    string
}

// DefaultRegistryDir returns $HOME/.claude/sessions, or "" when HOME is unset.
func DefaultRegistryDir() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return ""
	}
	return filepath.Join(h, ".claude", "sessions")
}

// Claude lists live Claude Code sessions from the registry. A row is
// published only when (1) it parses with a sessionId and pid, (2) the pid is
// alive with the registered starttime, and (3) the socket path is a socket.
// Rows that fail are returned in skipped with the reason; a registry that
// cannot be listed is an error, not an empty fleet.
func Claude(opts ClaudeOptions, now time.Time) (live []Local, skipped []Skipped, err error) {
	dir := opts.RegistryDir
	if dir == "" {
		dir = DefaultRegistryDir()
	}
	if dir == "" {
		return nil, nil, errors.New("claude registry dir unknown: HOME unset and no --registry")
	}
	proc := opts.Proc
	if proc.Root == "" {
		proc.Root = "/proc"
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("claude registry: %w", err)
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	user := opts.UserSettings
	if user == "" {
		user = filepath.Join(filepath.Dir(filepath.Clean(dir)), "settings.json")
	}
	inbound := newInboundDeriver(InboundOptions{ManagedSettings: opts.ManagedSettings, UserSettings: user, Proc: proc})
	for _, n := range names {
		path := filepath.Join(dir, n)
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			skipped = append(skipped, Skipped{Source: path, Reason: "unreadable: " + rerr.Error()})
			continue
		}
		var e registryEntry
		if jerr := json.Unmarshal(b, &e); jerr != nil {
			skipped = append(skipped, Skipped{Source: path, Reason: "not json: " + jerr.Error()})
			continue
		}
		if e.SessionID == "" || e.PID <= 0 {
			skipped = append(skipped, Skipped{Source: path, Reason: "missing sessionId or pid"})
			continue
		}
		if base := strings.TrimSuffix(n, ".json"); base != strconv.Itoa(e.PID) {
			skipped = append(skipped, Skipped{Source: path, Reason: fmt.Sprintf("filename pid %s != pid field %d", base, e.PID)})
			continue
		}
		if !opts.IncludeHidden && e.Spare {
			skipped = append(skipped, Skipped{Source: path, Reason: "spare pool process (unclaimed bg-spare), hidden like ListAgents"})
			continue
		}
		if !opts.IncludeHidden && e.ParkedJobID != nil && *e.ParkedJobID != "" {
			skipped = append(skipped, Skipped{Source: path, Reason: "parked (parkedJobId set), hidden like ListAgents"})
			continue
		}
		if e.ProcStart == "" {
			skipped = append(skipped, Skipped{Source: path, Reason: "no procStart; liveness undeterminable"})
			continue
		}
		alive, aerr := proc.Alive(e.PID, e.ProcStart)
		if aerr != nil {
			skipped = append(skipped, Skipped{Source: path, Reason: "liveness UNKNOWN: " + aerr.Error()})
			continue
		}
		if !alive {
			skipped = append(skipped, Skipped{Source: path, Reason: "pid dead or reused (starttime mismatch)"})
			continue
		}
		inbox := InboxNone
		if e.MessagingSocketPath != "" {
			st, serr := os.Stat(e.MessagingSocketPath)
			// An alive session whose socket is gone or not a socket is still a
			// session (bare mode looks the same); it is published with inbox
			// "none" so a reader sees it exists but cannot be messaged.
			if serr == nil && st.Mode()&os.ModeSocket != 0 {
				inbox = InboxUDS
			}
		}
		ib := inbound.derive(e.PID, e.Cwd)
		live = append(live, Local{
			Session: Session{
				SessionID:     e.SessionID,
				Name:          e.Name,
				NameSource:    e.NameSource,
				Tool:          ToolClaude,
				Kind:          e.Kind,
				Status:        e.Status,
				Cwd:           e.Cwd,
				PID:           e.PID,
				ProcStart:     e.ProcStart,
				Tmux:          e.Tmux,
				JobID:         e.JobID,
				Spare:         e.Spare,
				Parked:        e.ParkedJobID != nil && *e.ParkedJobID != "",
				Inbox:         inbox,
				Inbound:       ib.Value,
				InboundSource: ib.Source,
				InboundReason: ib.Reason,
				SeenAt:        now,
			},
			SocketPath: e.MessagingSocketPath,
		})
	}
	return live, skipped, nil
}
