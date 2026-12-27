package probe

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The deploy collector reports how fresh the fleet scripts deploy checkout is
// on this host (the git checkout kept current by hg-deploy-checkout.timer).
// Like iperf3 it is a FACT, never an input to a label, and a failure never
// adds to Report.Errors.
//
// Facts published when Options.DeployScriptsDir is set (fixed vocabulary):
//
//	deploy.scripts_state         observed | absent | error
//	deploy.scripts_reason        a code, empty when observed: no_checkout, git_unreadable,
//	                             no_head, bad_head, bad_ref, ref_unresolved
//	deploy.scripts_sha           full commit sha of the checkout's HEAD (observed only)
//	deploy.scripts_committed_at  RFC 3339 UTC commit time, when git could tell (observed only)
//	deploy.timer_active          active | inactive | absent | unknown
//	deploy.timer_last_trigger    RFC 3339 UTC time of the timer's last run, or empty
//
// No path is ever published: only the enums, a hex sha and two timestamps.
// HEAD is resolved by reading the repository files (symbolic ref, loose ref,
// packed-refs, a .git file pointing at a worktree gitdir) with no git process;
// only the commit time spawns `git log -1`, with a 2 s timeout.
const (
	factDeployState       = "deploy.scripts_state"
	factDeployReason      = "deploy.scripts_reason"
	factDeploySha         = "deploy.scripts_sha"
	factDeployCommittedAt = "deploy.scripts_committed_at"
	factDeployTimer       = "deploy.timer_active"
	factDeployTimerLast   = "deploy.timer_last_trigger"

	// Deploy states.
	DeployObserved = "observed"
	DeployAbsent   = "absent"
	DeployError    = "error"

	// DefaultDeployTimer is the user timer that keeps the checkout fresh.
	DefaultDeployTimer = "hg-deploy-checkout.timer"

	deployCmdTimeout = 2 * time.Second
	deployMaxFile    = 4 << 20
)

// DefaultDeployScriptsDir is the checkout path for the user running the probe:
// $FLEET_DEPLOY_SCRIPTS_DIR when set, else $HOME/.local/share/fleet/deploy/scripts,
// else "" (the collector is off).
func DefaultDeployScriptsDir(getenv func(string) string) string {
	if d := getenv("FLEET_DEPLOY_SCRIPTS_DIR"); d != "" {
		return d
	}
	if h := getenv("HOME"); h != "" {
		return path.Join(h, ".local", "share", "fleet", "deploy", "scripts")
	}
	return ""
}

func collectDeploy(ctx context.Context, src Source, o Options, facts map[string]string) {
	dir := o.DeployScriptsDir
	if dir == "" {
		return
	}
	timerName := o.DeployTimer
	if timerName == "" {
		timerName = DefaultDeployTimer
	}
	if !path.IsAbs(dir) {
		facts[factDeployState], facts[factDeployReason] = DeployError, "no_checkout"
	} else {
		sha, state, reason := resolveCheckoutHead(src, path.Clean(dir))
		facts[factDeployState] = state
		if reason != "" {
			facts[factDeployReason] = reason
		}
		if state == DeployObserved {
			facts[factDeploySha] = sha
			if t, ok := commitTime(ctx, src, path.Clean(dir), sha); ok {
				facts[factDeployCommittedAt] = t.UTC().Format(time.RFC3339)
			}
		}
	}
	active, last := timerState(ctx, src, timerName)
	facts[factDeployTimer] = active
	if !last.IsZero() {
		facts[factDeployTimerLast] = last.UTC().Format(time.RFC3339)
	}
}

func isHexSha(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func readSmall(src Source, p string) (string, error) {
	b, err := src.ReadFile(p)
	if err != nil {
		return "", err
	}
	if len(b) > deployMaxFile {
		return "", errors.New("too large")
	}
	return string(b), nil
}

func absJoin(base, p string) string {
	if path.IsAbs(p) {
		return path.Clean(p)
	}
	return path.Join(base, p)
}

// resolveCheckoutHead returns the full sha HEAD points at, or (state, reason)
// for a checkout that is not there (absent) or cannot be read (error).
func resolveCheckoutHead(src Source, dir string) (sha, state, reason string) {
	gitdir := path.Join(dir, ".git")
	if body, err := readSmall(src, gitdir); err == nil {
		// A .git file: "gitdir: <path>", relative to the checkout.
		first := strings.TrimSpace(strings.SplitN(body, "\n", 2)[0])
		if !strings.HasPrefix(first, "gitdir:") {
			return "", DeployError, "git_unreadable"
		}
		gitdir = absJoin(dir, strings.TrimSpace(strings.TrimPrefix(first, "gitdir:")))
	} else if errors.Is(err, fs.ErrNotExist) {
		return "", DeployAbsent, "no_checkout"
	} else if !errors.Is(err, syscall.EISDIR) {
		return "", DeployError, "git_unreadable"
	}
	head, err := readSmall(src, path.Join(gitdir, "HEAD"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", DeployError, "no_head"
		}
		return "", DeployError, "git_unreadable"
	}
	head = strings.TrimSpace(head)
	if isHexSha(head) {
		return head, DeployObserved, "" // detached
	}
	if !strings.HasPrefix(head, "ref:") {
		return "", DeployError, "bad_head"
	}
	ref := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
	if !strings.HasPrefix(ref, "refs/") || strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\x00\\") {
		return "", DeployError, "bad_ref"
	}
	// A linked worktree keeps its branches in the common dir.
	common := gitdir
	if c, err := readSmall(src, path.Join(gitdir, "commondir")); err == nil && strings.TrimSpace(c) != "" {
		common = absJoin(gitdir, strings.TrimSpace(c))
	}
	dirs := []string{gitdir}
	if common != gitdir {
		dirs = append(dirs, common)
	}
	for _, d := range dirs {
		if b, err := readSmall(src, path.Join(d, ref)); err == nil {
			if s := strings.TrimSpace(b); isHexSha(s) {
				return s, DeployObserved, ""
			}
			return "", DeployError, "ref_unresolved"
		}
	}
	for _, d := range dirs {
		b, err := readSmall(src, path.Join(d, "packed-refs"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(b, "\n") {
			if line == "" || line[0] == '#' || line[0] == '^' {
				continue
			}
			f := strings.Fields(line)
			if len(f) == 2 && f[1] == ref && isHexSha(f[0]) {
				return f[0], DeployObserved, ""
			}
		}
	}
	return "", DeployError, "ref_unresolved"
}

// commitTime asks git for the commit time of sha (the one process this
// collector may spawn, 2 s at most). Anything but a positive integer is "not
// known" and the fact is left out.
func commitTime(ctx context.Context, src Source, dir, sha string) (time.Time, bool) {
	ctx, cancel := context.WithTimeout(ctx, deployCmdTimeout)
	defer cancel()
	out, err := src.Run(ctx, "git", "-C", dir, "log", "-1", "--format=%ct", sha)
	if err != nil {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(n, 0).UTC(), true
}

// timerState reads the user timer through systemctl (2 s at most). The
// timestamp is requested in UTC (systemd 247+): a local zone abbreviation
// cannot be parsed back reliably, so any other form leaves last_trigger empty.
func timerState(ctx context.Context, src Source, unit string) (active string, last time.Time) {
	ctx, cancel := context.WithTimeout(ctx, deployCmdTimeout)
	defer cancel()
	out, err := src.Run(ctx, "systemctl", "--user", "show", "--timestamp=utc",
		"-p", "LoadState,ActiveState,LastTriggerUSec", unit)
	if err != nil {
		return "unknown", time.Time{}
	}
	props := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if props["LoadState"] == "not-found" {
		return "absent", time.Time{}
	}
	switch props["ActiveState"] {
	case "active", "activating", "reloading":
		active = "active"
	case "inactive", "failed", "deactivating":
		active = "inactive"
	default:
		active = "unknown"
	}
	if v := props["LastTriggerUSec"]; strings.HasSuffix(v, " UTC") {
		if t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", v); err == nil {
			last = t.UTC()
		}
	}
	return active, last
}
