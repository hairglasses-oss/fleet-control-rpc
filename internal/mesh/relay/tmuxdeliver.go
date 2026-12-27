package relay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

// Tmux is the slice of tmux the Codex delivery path needs. The fleet's
// /usr/local/bin/tmux shim refuses send-keys to non-agent panes; a refusal
// surfaces as an error here and the message stays queued.
type Tmux interface {
	Capture(ctx context.Context, socket, target string) (string, error)
	SendLine(ctx context.Context, socket, target, text string) error
}

// CLITmux runs the tmux binary.
type CLITmux struct{ Bin string }

func (c CLITmux) args(socket string, rest ...string) []string {
	if socket != "" {
		return append([]string{"-L", socket}, rest...)
	}
	return rest
}

func (c CLITmux) bin() string {
	if c.Bin == "" {
		return "tmux"
	}
	return c.Bin
}

// Capture returns the visible pane text.
func (c CLITmux) Capture(ctx context.Context, socket, target string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, c.bin(), c.args(socket, "capture-pane", "-p", "-t", target)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	b, err := cmd.Output()
	return string(b), err
}

// SendLine types text literally, then Enter.
func (c CLITmux) SendLine(ctx context.Context, socket, target, text string) error {
	return errors.New("terminal injection disabled; use native owner or durable mailbox")
}

// codexIdlePrompt is the empty composer line Codex CLI shows when it is
// waiting for input. Observed 7:20 PM PST on node-2 pane
// NODE-2_codex_project_16:1.1: "› Ask Codex to do anything". A
// composer with text in it does not match, so a half-typed line is never
// appended to.
var codexIdlePrompt = regexp.MustCompile(`(?m)^\s*›\s+Ask Codex to do anything\s*$`)

// CodexAtPrompt reports whether the captured pane shows an idle composer.
func CodexAtPrompt(capture string) bool {
	lines := strings.Split(strings.TrimRight(capture, "\n"), "\n")
	start := len(lines) - 8
	if start < 0 {
		start = 0
	}
	return codexIdlePrompt.MatchString(strings.Join(lines[start:], "\n"))
}

// tmuxQueue holds messages for a Codex pane that was busy; drained on every
// discovery tick. Cap 50 per target, like the inbox.
type tmuxQueue struct {
	mu    sync.Mutex
	items map[string][]queued // session_id -> FIFO
}

type queued struct {
	in     Inbound
	fromAs string
	msgID  string
	at     time.Time
}

const tmuxQueueCap = 50

var errTmuxQueueFull = errors.New("tmux queue full (50) for that session")

func (q *tmuxQueue) push(sid string, it queued) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.items == nil {
		q.items = map[string][]queued{}
	}
	if len(q.items[sid]) >= tmuxQueueCap {
		return errTmuxQueueFull
	}
	q.items[sid] = append(q.items[sid], it)
	return nil
}

func (q *tmuxQueue) depth(sid string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items[sid])
}

// SanitizeCodexTrigger guards against leading '/', '!', '@' composer triggers
// by prepending a space so Codex does not interpret them as commands.
func SanitizeCodexTrigger(body string) string {
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		trimmed := strings.TrimLeft(l, " \t\r")
		if len(trimmed) > 0 {
			switch trimmed[0] {
			case '/', '!', '@':
				lines[i] = " " + l
			}
		}
	}
	return strings.Join(lines, "\n")
}

// codexLine renders a message as one composer line. Codex's composer submits
// on Enter, so newlines are folded to " ⏎ " and the sender is named up front;
// the receiving agent reads it as plain text, exactly like a Claude inbox
// message. Nothing is executed. Leading composer triggers ('/', '!', '@') are sanitized.
func codexLine(fromAs, body string) string {
	clean := SanitizeCodexTrigger(body)
	flat := strings.ReplaceAll(strings.ReplaceAll(clean, "\r\n", "\n"), "\n", " ⏎ ")
	return "[fleet-mesh message from " + fromAs + "] " + flat
}

// deliverTmux writes one message into a Codex pane if its composer is idle,
// else queues it. Returns the verdict and reason.
func (r *Relay) deliverTmux(ctx context.Context, loc discover.Local, in Inbound, fromAs, msgID string) (string, string) {
	if r.tmux == nil {
		return "NO_SESSION", "codex delivery disabled (no tmux runner)"
	}
	socket, target := discover.SplitTmuxTarget(loc.Tmux)
	if target == "" {
		return "NO_SESSION", "codex session has no tmux pane target"
	}
	cap, err := r.tmux.Capture(ctx, socket, target)
	if err != nil {
		return "UNKNOWN", "capture-pane: " + err.Error()
	}
	if !CodexAtPrompt(cap) {
		if err := r.tmuxq.push(loc.SessionID, queued{in: in, fromAs: fromAs, msgID: msgID, at: time.Now()}); err != nil {
			return "RATE_LIMITED", err.Error()
		}
		return "HELD", fmt.Sprintf("codex composer busy; queued at depth %d, retried every %s", r.tmuxq.depth(loc.SessionID), time.Duration(r.cfg.DiscoverEvery))
	}
	if err := r.tmux.SendLine(ctx, socket, target, codexLine(fromAs, in.Body)); err != nil {
		return "REFUSED", "send-keys: " + err.Error()
	}
	return "QUEUED", "typed into the codex composer and submitted (no ack exists on this path)"
}

// drainTmux retries held Codex messages; called on the discovery tick.
func (r *Relay) drainTmux(ctx context.Context) {
	if r.tmux == nil {
		return
	}
	r.tmuxq.mu.Lock()
	sids := make([]string, 0, len(r.tmuxq.items))
	for sid := range r.tmuxq.items {
		sids = append(sids, sid)
	}
	r.tmuxq.mu.Unlock()
	for _, sid := range sids {
		loc, why := r.Resolve(sid)
		if why != "" {
			r.tmuxq.mu.Lock()
			n := len(r.tmuxq.items[sid])
			delete(r.tmuxq.items, sid)
			r.tmuxq.mu.Unlock()
			r.log.Warn("tmux", "event", "tmux_drop", "to_session", sid, "dropped", n, "reason", "codex session gone: "+why)
			continue
		}
		for {
			r.tmuxq.mu.Lock()
			q := r.tmuxq.items[sid]
			if len(q) == 0 {
				delete(r.tmuxq.items, sid)
				r.tmuxq.mu.Unlock()
				break
			}
			head := q[0]
			r.tmuxq.mu.Unlock()
			socket, target := discover.SplitTmuxTarget(loc.Tmux)
			cap, err := r.tmux.Capture(ctx, socket, target)
			if err != nil || !CodexAtPrompt(cap) {
				break // still busy; keep the queue
			}
			v := "QUEUED"
			reason := "drained"
			if err := r.tmux.SendLine(ctx, socket, target, codexLine(head.fromAs, head.in.Body)); err != nil {
				v, reason = "REFUSED", err.Error()
			}
			r.tmuxq.mu.Lock()
			if cur := r.tmuxq.items[sid]; len(cur) > 0 {
				r.tmuxq.items[sid] = cur[1:]
			}
			r.tmuxq.mu.Unlock()
			r.log.Info("tmux", "event", "tmux_drain", "from_host", head.in.FromHost, "from_session", head.in.FromSession, "to_host", r.cfg.Host, "to_session", sid, "bytes", len(head.in.Body), "verdict", v, "reason", reason, "msg_id", head.msgID, "held_s", int(time.Since(head.at).Seconds()))
			if v == "REFUSED" {
				break
			}
		}
	}
}
