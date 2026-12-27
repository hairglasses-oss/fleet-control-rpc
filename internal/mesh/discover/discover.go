package discover

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Options for a full host discovery.
type Options struct {
	ProviderBindings string // Optional native-owner metadata, not transcript state.
	Host             string // default: os.Hostname()
	RegistryDir      string // Claude registry; default $HOME/.claude/sessions
	ProcRoot         string // default /proc
	NoCodex          bool   // skip the process scan
	NoAgy            bool   // skip the AGY process scan
	// IncludeHidden also publishes spare-pool and parked Claude rows, which
	// ListAgents hides. Default off so the two listings agree.
	IncludeHidden bool
	// ManagedSettings and UserSettings override the settings files the inbound
	// derivation reads (tests, --managed-settings, --user-settings).
	ManagedSettings string
	UserSettings    string
	// TmuxPanes, when non-nil, replaces running `tmux list-panes -a`. Tests and
	// the --panes flag use it. Set TmuxPanes to a non-nil empty string to mean
	// "no panes" without running tmux.
	TmuxPanes *string
	// TmuxBin is the tmux executable; default "tmux". The fleet wraps
	// /usr/local/bin/tmux with a policy shim that refuses send-keys to
	// non-agent panes; list-panes is read-only and passes.
	TmuxBin string
	// TmuxSockets overrides the socket list (tests). TmuxSocketDirs overrides
	// the directories TmuxSockets searches. Pane targets from a non-default
	// server are prefixed "<socket>@" so attach and send-keys can find it.
	TmuxSockets    []string
	TmuxSocketDirs []string
	// Now overrides the clock in tests.
	Now func() time.Time
}

// Run performs one discovery. It never returns an empty report with a nil
// error when a source could not be read: the failure is in Errors and the
// rows that were readable are still returned.
func Run(ctx context.Context, o Options) (Report, []Local) {
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	t := now().UTC()
	host := o.Host
	if host == "" {
		if h, err := os.Hostname(); err == nil {
			host = shortHost(h)
		} else {
			host = "unknown"
		}
	}
	rep := Report{Schema: Schema, Host: host, ObservedAt: t}
	// Default the root here, not only inside Claude and Codex: qualifyClaudeTmux
	// walks ppids with this same Proc, and with an empty Root every read was
	// "/<pid>/stat", so no Claude pane was ever found live (Observed
	// on node-1 after PR #52: mesh-probe-a stayed "cwd-a:@1.%1").
	proc := Proc{Root: o.ProcRoot}
	if proc.Root == "" {
		proc.Root = "/proc"
	}

	cl, sk, err := Claude(ClaudeOptions{RegistryDir: o.RegistryDir, Proc: proc, IncludeHidden: o.IncludeHidden, ManagedSettings: o.ManagedSettings, UserSettings: o.UserSettings}, t)
	rep.Skipped = append(rep.Skipped, sk...)
	if err != nil {
		rep.Errors = append(rep.Errors, err.Error())
	}
	var panes map[int]string
	var perr string
	if !o.NoCodex || !o.NoAgy || anyTmux(cl) {
		panes, perr = paneTable(ctx, o)
	}
	qualifyClaudeTmux(proc, cl, panes)
	all := append([]Local(nil), cl...)

	var cxRows, agRows []Local
	if !o.NoCodex {
		cx, csk, cerr := Codex(CodexOptions{Proc: proc, Panes: panes, Host: host, Skip: skipCodexWrappers}, t)
		rep.Skipped = append(rep.Skipped, csk...)
		if cerr != nil {
			rep.Errors = append(rep.Errors, cerr.Error())
		}
		cxRows = cx
		all = append(all, cx...)
	}

	if !o.NoAgy {
		ag, ask, aerr := Agy(AgyOptions{Proc: proc, Panes: panes, Host: host}, t)
		rep.Skipped = append(rep.Skipped, ask...)
		if aerr != nil {
			rep.Errors = append(rep.Errors, aerr.Error())
		}
		agRows = ag
		all = append(all, ag...)
	}

	if perr != "" {
		needsQualification := anyTmux(cl) || len(cxRows) > 0 || len(agRows) > 0
		if strings.HasPrefix(perr, "tmux: no live server") {
			if needsQualification {
				rep.Errors = append(rep.Errors, perr)
			}
		} else if !o.NoCodex || !o.NoAgy || anyTmux(cl) {
			rep.Errors = append(rep.Errors, perr)
		}
	}

	if o.ProviderBindings != "" {
		var bindErr error
		all, bindErr = BindNativeOwners(o.ProviderBindings, host, proc, t, all)
		if bindErr != nil {
			rep.Errors = append(rep.Errors, bindErr.Error())
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Tool != all[j].Tool {
			return all[i].Tool < all[j].Tool
		}
		return all[i].PID < all[j].PID
	})
	rep.Sessions = make([]Session, len(all))
	for i := range all {
		rep.Sessions[i] = all[i].Session
	}
	return rep, all
}

func anyTmux(ls []Local) bool {
	for _, l := range ls {
		if l.Tmux != "" {
			return true
		}
	}
	return false
}

// qualifyClaudeTmux gives a Claude registry tmux target its "<socket>@" prefix
// when the session's pane lives on a non-default tmux server. The registry
// records "session:@window.%pane" with no socket, so an attach hint built from
// it alone names a session the default server does not have: observed with a session on `tmux -L meshprobe` got
// "tmux attach -t cwd-a" and `tmux has-session -t cwd-a` failed. The pane is
// found the way Codex panes are, by walking ppid up to a pane shell pid. When
// the live pane's session name differs from the registry's (the launcher
// renames placed sessions), the live pane target wins. No pane found, or a
// pane on the default server, leaves the registry value unchanged.
func qualifyClaudeTmux(proc Proc, ls []Local, panes map[int]string) {
	for i := range ls {
		s := &ls[i].Session
		if s.Tmux == "" {
			continue
		}
		if sock, _ := SplitTmuxTarget(s.Tmux); sock != "" {
			continue
		}
		pt, _ := paneFor(proc, s.PID, panes)
		sock, target := SplitTmuxTarget(pt)
		if sock == "" {
			continue
		}
		if strings.SplitN(s.Tmux, ":", 2)[0] == strings.SplitN(target, ":", 2)[0] {
			s.Tmux = sock + "@" + s.Tmux
		} else {
			s.Tmux = pt
		}
	}
}

func paneTable(ctx context.Context, o Options) (map[int]string, string) {
	if o.TmuxPanes != nil {
		m, bad := ParsePaneTable(*o.TmuxPanes)
		if bad > 0 {
			return m, "tmux pane table: " + itoa(bad) + " unparsable line(s)"
		}
		return m, ""
	}
	bin := o.TmuxBin
	if bin == "" {
		bin = "tmux"
	}
	socks := o.TmuxSockets
	if socks == nil {
		socks = TmuxSockets(o.TmuxSocketDirs)
	}
	if len(socks) == 0 {
		return nil, ""
	}
	merged := map[int]string{}
	var problems []string
	servers := 0
	for _, sock := range socks {
		if ctx.Err() != nil {
			break
		}
		cctx, cancel := context.WithTimeout(ctx, paneTimeout)
		cmd := exec.CommandContext(cctx, bin, "-S", sock, "list-panes", "-a", "-F", paneFormat)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		cmd.WaitDelay = paneWaitDelay
		b, err := cmd.Output()
		cancel()
		if err != nil {
			// A socket file whose server is gone is normal; it is not a pane.
			continue
		}
		servers++
		m, bad := ParsePaneTable(string(b))
		if bad > 0 {
			problems = append(problems, "tmux -S "+sock+": "+itoa(bad)+" unparsable line(s)")
		}
		prefix := ""
		if name := filepath.Base(sock); name != "default" {
			prefix = name + "@"
		}
		for pid, target := range m {
			merged[pid] = prefix + target
		}
	}
	if servers == 0 {
		// No live server on this host: Codex pane targets are UNKNOWN, say so.
		return nil, "tmux: no live server among " + itoa(len(socks)) + " socket(s) (codex pane targets UNKNOWN)"
	}
	return merged, strings.Join(problems, "; ")
}

const paneFormat = "#{?pane_dead,DEAD,#{pane_pid}} #{session_name}:#{window_index}.#{pane_index}"

var (
	paneTimeout   = 5 * time.Second
	paneWaitDelay = 2 * time.Second
)

// TmuxSockets lists every tmux server socket this user could own: the files
// under <dir>/tmux-<uid>/ for each dir ($TMUX_TMPDIR or /tmp, plus /tmp when
// different). Observed on node-1 and node-2: TMUX_TMPDIR=/run/user/1000,
// and fleet-controller's placed sessions run on `tmux -L agent-<id>` private servers
// there, so the default server alone misses them. dirs overrides the search
// (tests); the result is sorted with "default" first.
func TmuxSockets(dirs []string) []string {
	if dirs == nil {
		uid := itoa(os.Getuid())
		base := os.Getenv("TMUX_TMPDIR")
		if base == "" {
			base = "/tmp"
		}
		dirs = []string{filepath.Join(base, "tmux-"+uid)}
		if alt := filepath.Join("/tmp", "tmux-"+uid); alt != dirs[0] {
			dirs = append(dirs, alt)
		}
	}
	var out []string
	for _, d := range dirs {
		ents, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range ents {
			info, err := e.Info()
			if err != nil || info.Mode()&os.ModeSocket == 0 {
				continue
			}
			out = append(out, filepath.Join(d, e.Name()))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		di, dj := filepath.Base(out[i]) == "default", filepath.Base(out[j]) == "default"
		if di != dj {
			return di
		}
		return out[i] < out[j]
	})
	return out
}

// SplitTmuxTarget separates "[socket@]session:window.pane" into the tmux
// socket name ("" = default server) and the target.
func SplitTmuxTarget(t string) (socket, target string) {
	if i := strings.Index(t, "@"); i > 0 && !strings.ContainsAny(t[:i], ":.") {
		return t[:i], t[i+1:]
	}
	return "", t
}

// skipCodexWrappers excludes processes that are named codex but are not an
// interactive CLI: the codexkit MCP server and codex subcommands that run
// headless (exec, mcp, login, app-server).
func skipCodexWrappers(argv []string) bool {
	if len(argv) > 1 {
		switch argv[1] {
		case "exec", "mcp", "mcp-server", "login", "logout", "app-server", "completion", "queue", "archive", "delete", "unarchive", "doctor", "features", "debug", "remote-control", "--help", "-h", "--version", "-V":
			return true
		}
	}
	return false
}

// ShortHost trims a FQDN to its first label.
func ShortHost(h string) string {
	return shortHost(h)
}

func shortHost(h string) string {
	if i := strings.IndexByte(h, '.'); i > 0 {
		return h[:i]
	}
	return h
}

func itoa(n int) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = digits[n%10]
		n /= 10
	}
	return string(b[i:])
}
