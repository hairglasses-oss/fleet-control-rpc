package discover

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// CodexOptions configures the process scan. Codex has no inbox socket and no
// registry this package may read (its session files under ~/.codex/sessions
// are refused by the fleet's secret-read guard, Observed), so a
// Codex session is a process whose argv[0] basename is "codex", plus the tmux
// pane that owns it when one does.
type CodexOptions struct {
	Proc  Proc                     // default: /proc
	Panes map[int]string           // pane shell pid -> tmux target ("session:window.pane"); from PaneTable
	Host  string                   // for the synthetic session id
	Comm  []string                 // argv[0] basenames that count; default {"codex"}
	Skip  func(argv []string) bool // extra exclusion, e.g. codexkit-mcp wrappers
}

// Codex lists codex CLI processes. Each becomes a session with
// session_id "codex:<host>:<pid>:<starttime>" (stable while the process lives,
// never reused because starttime is part of it). When a tmux pane is found
// by walking ppid up to a pane shell pid, Inbox is "tmux"; otherwise "none".
func Codex(opts CodexOptions, now time.Time) (live []Local, skipped []Skipped, err error) {
	proc := opts.Proc
	if proc.Root == "" {
		proc.Root = "/proc"
	}
	comms := opts.Comm
	if len(comms) == 0 {
		comms = []string{"codex", "codex-real"}
	}
	pids, err := proc.Pids()
	if err != nil {
		return nil, nil, fmt.Errorf("codex scan: %w", err)
	}
	for _, pid := range pids {
		argv, aerr := proc.Cmdline(pid)
		if aerr != nil || len(argv) == 0 || argv[0] == "" {
			continue // kernel threads, vanished pids, other users' hidden procs
		}
		base := filepath.Base(argv[0])
		if !contains(comms, base) {
			continue
		}
		if opts.Skip != nil && opts.Skip(argv) {
			continue
		}
		start, serr := proc.StartTime(pid)
		if serr != nil {
			skipped = append(skipped, Skipped{Source: "/proc/" + strconv.Itoa(pid), Reason: "starttime UNKNOWN: " + serr.Error()})
			continue
		}
		cwd, _ := proc.Cwd(pid) // unreadable cwd is simply omitted
		pane, paneName := paneFor(proc, pid, opts.Panes)
		inbox := InboxNone
		nameSrc := "pid"
		name := "codex-" + strconv.Itoa(pid)
		if pane != "" {
			inbox = InboxTmux
			nameSrc = "tmux"
			name = paneName
		}
		processID := fmt.Sprintf("codex:%s:%d:%s", opts.Host, pid, start)
		threadID := resumeThread(argv)
		sessionID, identity := processID, "process_only; logical_thread_unknown"
		if threadID != "" {
			sessionID, identity = threadID, "native_resume_argv"
		}
		live = append(live, Local{
			Session: Session{
				SessionID: sessionID,
				ThreadID:  threadID, IdentitySource: identity, ProcessID: processID,
				Name:          name,
				NameSource:    nameSrc,
				Tool:          ToolCodex,
				Cwd:           cwd,
				PID:           pid,
				ProcStart:     start,
				Tmux:          pane,
				Inbox:         inbox,
				Inbound:       InboundUnknown,
				InboundReason: ReasonCodexNoInbound,
				SeenAt:        now,
			},
			PaneTarget: pane,
		})
	}
	return live, skipped, nil
}

// paneFor walks the parent chain (at most 16 hops) looking for a pid in the
// pane table. Returns the tmux target and the session-name part.
func paneFor(proc Proc, pid int, panes map[int]string) (target, name string) {
	if len(panes) == 0 {
		return "", ""
	}
	cur := pid
	for i := 0; i < 16 && cur > 1; i++ {
		if t, ok := panes[cur]; ok {
			return t, strings.SplitN(t, ":", 2)[0]
		}
		pp, err := proc.PPID(cur)
		if err != nil {
			return "", ""
		}
		cur = pp
	}
	return "", ""
}

// ParsePaneTable parses `tmux list-panes -a -F '#{pane_pid} #{session_name}:#{window_index}.#{pane_index}'`.
// Lines that do not parse are skipped; the count skipped is returned so a
// caller can report a partially unreadable table instead of an empty one.
func ParsePaneTable(out string) (map[int]string, int) {
	m := map[int]string{}
	bad := 0
	for _, raw := range strings.Split(out, "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		ln := strings.TrimRight(raw, " \t\r")
		idx := strings.IndexAny(ln, " \t")
		if idx <= 0 {
			bad++
			continue
		}
		head := ln[:idx]
		target := strings.TrimLeft(ln[idx+1:], " \t")
		if !validPaneTarget(target) {
			bad++
			continue
		}
		if head == "DEAD" {
			continue
		}
		pid, err := strconv.Atoi(head)
		if err != nil || pid <= 0 {
			bad++
			continue
		}
		m[pid] = target
	}
	return m, bad
}

func validPaneTarget(target string) bool {
	colon := strings.LastIndexByte(target, ':')
	if colon <= 0 {
		return false
	}
	if strings.TrimSpace(target[:colon]) == "" {
		return false
	}
	rest := target[colon+1:]
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 || dot >= len(rest)-1 {
		return false
	}
	return isDigits(rest[:dot]) && isDigits(rest[dot+1:])
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

var nativeUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Only an explicit native resume operand establishes a logical UUID. A prompt,
// pane label, PID or --last is not an identity authority.
func resumeThread(argv []string) string {
	for i := 1; i < len(argv)-1; i++ {
		if argv[i] == "--" {
			return ""
		}
		switch argv[i] {
		case "-c", "--config", "-m", "--model", "-C", "--cd", "-p", "--profile", "--remote", "--remote-auth-token-env", "--enable", "--disable":
			i++
			continue
		}
		if argv[i] == "resume" && nativeUUID.MatchString(argv[i+1]) {
			return strings.ToLower(argv[i+1])
		}
		if !strings.HasPrefix(argv[i], "-") {
			return ""
		}
	}
	return ""
}
