package probe

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The gitsync collector reports, per configured checkout, how far the checkout
// has drifted from origin/main and whether this host can actually reach origin.
// It exists because a host sat four mod versions behind for hours while every
// landing printed "UNREACHABLE fetch-failed" (a hung gh credential helper) and
// nothing at fleet level showed it. It publishes FACTS only and NEVER writes:
// the agent runs no fetch, pull, merge, reset, checkout or any other write git
// command, only rev-parse, symbolic-ref, rev-list, reflog, status and
// `ls-remote origin refs/heads/main`.
//
// Facts (fixed vocabulary):
//
//	gitsync.state              observed | error
//	gitsync.reason             error only: no_checkouts
//	gitsync.observed_at        RFC 3339 UTC, when this report was read
//	gitsync.agent_build        the agent's vcs.revision ("unknown" when absent)
//	gitsync.count              checkout rows published (observed only)
//	gitsync.dropped            configured checkouts beyond MaxGitSyncCheckouts (only when > 0)
//	gitsync.checkout.<i>       one row per checkout, space separated key=value, "-" is null:
//	                           name state(ok|absent|error) reason head origin_main behind ahead
//	                           branch dirty origin_main_age_s observed_at fetch remote_main
//	                           fetch_timeout_s fetch_elapsed_ms fetch_at
//
// fetch is the verdict of the bounded ls-remote: ok | fetch-auth-hang |
// fetch-auth-failed | network-down | error | pending (no result yet: the first
// probe of a daemon, which never waits on the network). The checkout path is
// never published, only its base name; every published string is reduced to a
// safe character set so a row can always be split on spaces.
const (
	factGSState      = "gitsync.state"
	factGSReason     = "gitsync.reason"
	factGSObservedAt = "gitsync.observed_at"
	factGSBuild      = "gitsync.agent_build"
	factGSCount      = "gitsync.count"
	factGSDropped    = "gitsync.dropped"
	factGSRowPrefix  = "gitsync.checkout."

	// EnvGitSyncCheckouts lists the checkouts to watch: absolute paths (or ~/
	// paths) separated by ":". There is no built-in list; with neither this
	// nor GitSyncOptions.Checkouts set, the block reports error no_checkouts.
	EnvGitSyncCheckouts = "FLEET_GITSYNC_CHECKOUTS"

	MaxGitSyncCheckouts        = 10
	DefaultGitSyncFetchTimeout = 15 * time.Second
	DefaultGitSyncFetchEvery   = 10 * time.Minute
	gitLocalTimeout            = 5 * time.Second
	gitOutMax                  = 1 << 20
	gitReasonMax               = 80
	gitFetchPending            = "pending"
	GitFetchOK                 = "ok"
	GitFetchHang               = "fetch-auth-hang"
	GitFetchAuthFailed         = "fetch-auth-failed"
	GitFetchNetworkDown        = "network-down"
	GitFetchError              = "error"
	GitRowOK, GitRowAbsent     = "ok", "absent"
	GitRowError                = "error"
)

var (
	gitSHARe  = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	gitURLRe  = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://\S+`)
	gitAtRe   = regexp.MustCompile(`\S*@\S*`)
	errGitOut = errors.New("git output too large")
)

// GitRunner runs one git command (args start after the program name) and
// returns its stdout and stderr. Tests inject a fake; the default is the real
// binary in its own process group, killed as a group when ctx ends.
type GitRunner func(ctx context.Context, env []string, args ...string) (stdout, stderr string, err error)

// GitSyncOptions tune the gitsync collector (Options.GitSync).
type GitSyncOptions struct {
	// Checkouts sets the list (default: EnvGitSyncCheckouts; there is no
	// built-in list).
	Checkouts []string
	// FetchTimeout bounds one ls-remote (default 15 s); FetchEvery is the
	// minimum time between ls-remotes of one checkout (default 10 min).
	FetchTimeout time.Duration
	FetchEvery   time.Duration
	// Wait makes Collect wait (bounded by its context) for the ls-remote
	// results instead of publishing the cached or pending verdict. One-shot
	// callers set it; the daemon does not, so a hung credential helper never
	// stretches a probe tick.
	Wait bool
	// Cache keeps the ls-remote verdicts across Collect calls; nil means the
	// package-wide cache.
	Cache *GitSyncCache
	// Git replaces the real git binary (tests).
	Git GitRunner
	// Build overrides the vcs.revision read from the build info (tests).
	Build string
}

// GitSyncCache holds the last ls-remote verdict of each checkout.
type GitSyncCache struct {
	mu sync.Mutex
	m  map[string]*gitFetchEntry
	wg sync.WaitGroup
}

type gitFetchEntry struct {
	res      gitFetch
	have     bool
	inflight bool
}

var defaultGitSyncCache = &GitSyncCache{}

type gitFetch struct {
	Verdict    string
	RemoteMain string
	Reason     string
	TimeoutS   int
	ElapsedMS  int64
	ObservedAt time.Time
}

type gitCheckout struct {
	Name, State, Reason string
	Head, OriginMain    string
	Behind, Ahead       *int
	Branch              string
	Dirty               *int
	OriginMainAgeS      *int64
	ObservedAt          time.Time
	Fetch               gitFetch
	path                string
}

// gitSyncLive is true only for a source that reads the live host: a captured
// tree (--root) or a no-exec source must not run git against this machine.
func gitSyncLive(src Source) bool {
	rs, ok := src.(RealSource)
	return ok && !rs.NoExec && (rs.Root == "" || rs.Root == "/")
}

func collectGitSync(ctx context.Context, src Source, o Options, now time.Time, facts map[string]string) {
	if !gitSyncLive(src) {
		return
	}
	clock := o.Now
	if clock == nil {
		clock = time.Now
	}
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	runGitSync(ctx, o.GitSync, getenv, clock, now, facts)
}

func gitSyncPaths(g GitSyncOptions, getenv func(string) string) (paths []string, dropped int) {
	home := getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	list := g.Checkouts
	if len(list) == 0 {
		if v := strings.TrimSpace(getenv(EnvGitSyncCheckouts)); v != "" {
			list = strings.Split(v, ":")
		}
	}
	for _, p := range list {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(p, "~/"); ok && home != "" {
			p = filepath.Join(home, rest)
		}
		paths = append(paths, filepath.Clean(p))
	}
	if len(paths) > MaxGitSyncCheckouts {
		dropped = len(paths) - MaxGitSyncCheckouts
		paths = paths[:MaxGitSyncCheckouts]
	}
	return paths, dropped
}

func gitBuild(g GitSyncOptions) string {
	if g.Build != "" {
		return hotSafe(g.Build, 40)
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return hotSafe(s.Value, 40)
			}
		}
	}
	return "unknown"
}

func runGitSync(ctx context.Context, g GitSyncOptions, getenv func(string) string, clock func() time.Time, now time.Time, facts map[string]string) {
	facts[factGSObservedAt] = now.UTC().Format(time.RFC3339)
	facts[factGSBuild] = gitBuild(g)
	paths, dropped := gitSyncPaths(g, getenv)
	if len(paths) == 0 {
		facts[factGSState], facts[factGSReason] = "error", "no_checkouts"
		return
	}
	run := g.Git
	if run == nil {
		run = realGitRunner("git")
	}
	cache := g.Cache
	if cache == nil {
		cache = defaultGitSyncCache
	}
	timeout := g.FetchTimeout
	if timeout <= 0 {
		timeout = DefaultGitSyncFetchTimeout
	}
	every := g.FetchEvery
	if every <= 0 {
		every = DefaultGitSyncFetchEvery
	}

	rows := make([]gitCheckout, len(paths))
	for i, p := range paths {
		rows[i] = readGitCheckout(ctx, run, p, now)
	}
	// ls-remote runs in the background (one per checkout, at most one per
	// FetchEvery): a hung credential helper costs 15 s of a goroutine, never of
	// the probe tick, and the next tick publishes the verdict.
	for i := range rows {
		if rows[i].State != GitRowOK {
			continue
		}
		if cache.claim(rows[i].path, now, every) {
			cache.wg.Add(1)
			go func(p string) {
				defer cache.wg.Done()
				cache.store(p, lsRemoteMain(run, p, timeout, clock))
			}(rows[i].path)
		}
	}
	if g.Wait {
		done := make(chan struct{})
		go func() { cache.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	for i := range rows {
		if rows[i].State != GitRowOK {
			continue
		}
		rows[i].Fetch = cache.get(rows[i].path)
	}

	facts[factGSState] = "observed"
	facts[factGSCount] = strconv.Itoa(len(rows))
	if dropped > 0 {
		facts[factGSDropped] = strconv.Itoa(dropped)
	}
	for i, r := range rows {
		facts[factGSRowPrefix+strconv.Itoa(i)] = r.entry()
	}
}

// claim reports whether the caller must start a refresh of path now, and marks
// it in flight when so.
func (c *GitSyncCache) claim(path string, now time.Time, every time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*gitFetchEntry{}
	}
	e := c.m[path]
	if e == nil {
		e = &gitFetchEntry{}
		c.m[path] = e
	}
	if e.inflight {
		return false
	}
	if e.have && now.Sub(e.res.ObservedAt) < every {
		return false
	}
	e.inflight = true
	return true
}

func (c *GitSyncCache) store(path string, f gitFetch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[path]
	e.res, e.have, e.inflight = f, true, false
}

// get is the last verdict, or the pending placeholder when none has finished.
func (c *GitSyncCache) get(path string) gitFetch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.m[path]; e != nil && e.have {
		return e.res
	}
	return gitFetch{Verdict: gitFetchPending}
}

func gitArgs(path string, rest ...string) []string {
	return append([]string{"-C", path, "-c", "core.fsmonitor=false", "-c", "gc.auto=0"}, rest...)
}

var gitLocalEnv = []string{"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}

// gitLocal runs one local read-only git command under its own timeout.
func gitLocal(ctx context.Context, run GitRunner, path string, rest ...string) (string, string, error) {
	cctx, cancel := context.WithTimeout(ctx, gitLocalTimeout)
	defer cancel()
	out, errOut, err := run(cctx, gitLocalEnv, gitArgs(path, rest...)...)
	if err == nil && cctx.Err() != nil {
		err = cctx.Err()
	}
	return strings.TrimSpace(out), errOut, err
}

func readGitCheckout(ctx context.Context, run GitRunner, path string, now time.Time) gitCheckout {
	r := gitCheckout{Name: filepath.Base(path), State: GitRowOK, ObservedAt: now.UTC(), path: path}
	fail := func(state, reason string) gitCheckout {
		r.State, r.Reason = state, reason
		return r
	}
	fi, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fail(GitRowAbsent, "path_missing")
	case err != nil:
		return fail(GitRowError, "stat_failed")
	case !fi.IsDir():
		return fail(GitRowError, "not_a_repo")
	}
	out, errOut, err := gitLocal(ctx, run, path, "rev-parse", "--is-inside-work-tree")
	if err != nil || out != "true" {
		return fail(GitRowError, gitLocalReason(errOut, err))
	}
	if out, _, err := gitLocal(ctx, run, path, "rev-parse", "--verify", "-q", "HEAD"); err == nil && gitSHARe.MatchString(out) {
		r.Head = out
	}
	if out, _, err := gitLocal(ctx, run, path, "rev-parse", "--verify", "-q", "refs/remotes/origin/main"); err == nil && gitSHARe.MatchString(out) {
		r.OriginMain = out
	}
	if out, _, err := gitLocal(ctx, run, path, "symbolic-ref", "--short", "-q", "HEAD"); err == nil {
		r.Branch = out
	}
	if r.Head != "" && r.OriginMain != "" {
		// left is HEAD-only (ahead), right is origin/main-only (behind).
		if out, _, err := gitLocal(ctx, run, path, "rev-list", "--left-right", "--count", "HEAD...refs/remotes/origin/main"); err == nil {
			if f := strings.Fields(out); len(f) == 2 {
				a, e1 := strconv.Atoi(f[0])
				b, e2 := strconv.Atoi(f[1])
				if e1 == nil && e2 == nil && a >= 0 && b >= 0 {
					r.Ahead, r.Behind = &a, &b
				}
			}
		}
	}
	if out, _, err := gitLocal(ctx, run, path, "status", "--porcelain"); err == nil {
		n := 0
		if out != "" {
			n = strings.Count(out, "\n") + 1
		}
		r.Dirty = &n
	}
	if r.OriginMain != "" {
		r.OriginMainAgeS = originMainAge(ctx, run, path, now)
	}
	return r
}

func gitLocalReason(stderr string, err error) string {
	l := strings.ToLower(stderr)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return "git_unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "git_timeout"
	case strings.Contains(l, "not a git repository"):
		return "not_a_repo"
	case strings.Contains(l, "dubious ownership"):
		return "unsafe_directory"
	}
	return "git_failed"
}

// originMainAge is the seconds since refs/remotes/origin/main last changed: the
// newest reflog entry of that ref, else the loose ref file's mtime, else nil.
func originMainAge(ctx context.Context, run GitRunner, path string, now time.Time) *int64 {
	age := func(t time.Time) *int64 {
		s := int64(now.Sub(t) / time.Second)
		if s < 0 {
			s = 0
		}
		return &s
	}
	if out, _, err := gitLocal(ctx, run, path, "reflog", "show", "--format=%ct", "-n", "1", "refs/remotes/origin/main"); err == nil {
		if sec, e := strconv.ParseInt(out, 10, 64); e == nil && sec > 0 {
			return age(time.Unix(sec, 0))
		}
	}
	if out, _, err := gitLocal(ctx, run, path, "rev-parse", "--git-path", "refs/remotes/origin/main"); err == nil && out != "" {
		if !filepath.IsAbs(out) {
			out = filepath.Join(path, out)
		}
		if fi, e := os.Stat(out); e == nil {
			return age(fi.ModTime())
		}
	}
	return nil
}

// lsRemoteMain runs the bounded `git ls-remote origin refs/heads/main`. It
// deliberately leaves credential.helper alone: whether that helper hangs is
// exactly what is being measured.
func lsRemoteMain(run GitRunner, path string, timeout time.Duration, clock func() time.Time) gitFetch {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"}
	out, errOut, err := run(ctx, env, gitArgs(path, "ls-remote", "origin", "refs/heads/main")...)
	f := classifyLsRemote(out, errOut, err, ctx.Err() != nil)
	f.TimeoutS = int(timeout / time.Second)
	f.ElapsedMS = time.Since(start).Milliseconds()
	f.ObservedAt = clock().UTC()
	return f
}

func classifyLsRemote(stdout, stderr string, err error, timedOut bool) gitFetch {
	if timedOut {
		return gitFetch{Verdict: GitFetchHang, Reason: "timeout"}
	}
	if err == nil {
		line, _, _ := strings.Cut(strings.TrimSpace(stdout), "\n")
		sha, ref, ok := strings.Cut(line, "\t")
		switch {
		case line == "":
			return gitFetch{Verdict: GitFetchError, Reason: "no_main_ref"}
		case ok && gitSHARe.MatchString(sha) && strings.TrimSpace(ref) == "refs/heads/main":
			return gitFetch{Verdict: GitFetchOK, RemoteMain: sha}
		}
		return gitFetch{Verdict: GitFetchError, Reason: "unparsable_output"}
	}
	if errors.Is(err, exec.ErrNotFound) {
		return gitFetch{Verdict: GitFetchError, Reason: "git_unavailable"}
	}
	l := strings.ToLower(stderr)
	for _, s := range []string{
		"authentication failed", "could not read username", "could not read password",
		"terminal prompts disabled", "permission denied", "access denied", "invalid credentials",
		"repository not found", "returned error: 401", "returned error: 403", "http 401", "http 403",
		"bad credentials", "publickey",
	} {
		if strings.Contains(l, s) {
			return gitFetch{Verdict: GitFetchAuthFailed, Reason: gitSafeReason(stderr)}
		}
	}
	for _, s := range []string{
		"could not resolve host", "could not resolve hostname", "name or service not known",
		"temporary failure in name resolution", "failed to connect", "couldn't connect to server",
		"connection refused", "connection timed out", "operation timed out", "network is unreachable",
		"no route to host", "could not connect",
	} {
		if strings.Contains(l, s) {
			return gitFetch{Verdict: GitFetchNetworkDown, Reason: gitSafeReason(stderr)}
		}
	}
	return gitFetch{Verdict: GitFetchError, Reason: gitSafeReason(stderr)}
}

// gitSafeReason is the first stderr line with URLs and anything containing "@"
// removed (userinfo, ssh remotes), reduced to the safe character set.
func gitSafeReason(stderr string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
	line = gitURLRe.ReplaceAllString(line, "url")
	line = gitAtRe.ReplaceAllString(line, "redacted")
	line = strings.TrimSpace(line)
	if line == "" {
		return "no_output"
	}
	return hotSafe(strings.Join(strings.Fields(line), "_"), gitReasonMax)
}

func gsInt(p *int) string {
	if p == nil {
		return "-"
	}
	return strconv.Itoa(*p)
}

func gsSHA(s string) string {
	if gitSHARe.MatchString(s) {
		return s
	}
	return "-"
}

func gsTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// entry renders the row as the gitsync.checkout.<i> fact value.
func (r gitCheckout) entry() string {
	age := "-"
	if r.OriginMainAgeS != nil {
		age = strconv.FormatInt(*r.OriginMainAgeS, 10)
	}
	reason := r.Reason
	if r.State == GitRowOK {
		reason = r.Fetch.Reason
	}
	tmo, el := "-", "-"
	if !r.Fetch.ObservedAt.IsZero() {
		tmo, el = strconv.Itoa(r.Fetch.TimeoutS), strconv.FormatInt(r.Fetch.ElapsedMS, 10)
	}
	fetch := r.Fetch.Verdict
	if r.State != GitRowOK {
		fetch = "-"
	}
	f := func(s string) string { return hotSafe(s, 80) }
	return "name=" + f(r.Name) +
		" state=" + r.State +
		" reason=" + f(reason) +
		" head=" + gsSHA(r.Head) +
		" origin_main=" + gsSHA(r.OriginMain) +
		" behind=" + gsInt(r.Behind) +
		" ahead=" + gsInt(r.Ahead) +
		" branch=" + f(r.Branch) +
		" dirty=" + gsInt(r.Dirty) +
		" origin_main_age_s=" + age +
		" observed_at=" + gsTime(r.ObservedAt) +
		" fetch=" + f(fetch) +
		" remote_main=" + gsSHA(r.Fetch.RemoteMain) +
		" fetch_timeout_s=" + tmo +
		" fetch_elapsed_ms=" + el +
		" fetch_at=" + gsTime(r.Fetch.ObservedAt)
}

// cappedBuf keeps at most gitOutMax bytes and remembers overflow: a truncated
// porcelain listing would be a wrong count, so overflow becomes an error.
type cappedBuf struct {
	b        bytes.Buffer
	overflow bool
}

func (c *cappedBuf) Write(p []byte) (int, error) {
	if room := gitOutMax - c.b.Len(); len(p) > room {
		c.overflow = true
		p = p[:max(room, 0)]
		c.b.Write(p)
		return len(p), nil
	}
	return c.b.Write(p)
}

func realGitRunner(bin string) GitRunner {
	return func(ctx context.Context, env []string, args ...string) (string, string, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = append(os.Environ(), env...)
		var so, se cappedBuf
		cmd.Stdout, cmd.Stderr = &so, &se
		gitOwnProcessGroup(cmd)
		cmd.WaitDelay = 2 * time.Second // a grandchild holding the pipes must not outlive the kill
		err := cmd.Run()
		if err == nil && so.overflow {
			err = errGitOut
		}
		return so.b.String(), se.b.String(), err
	}
}
