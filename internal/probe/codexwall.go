package probe

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The codexwall collector lists, per host, the Codex threads that stopped at a
// usage wall, so a takeover list does not have to be assembled by hand from
// session digests. It is READ-ONLY: it opens rollout files under a Codex home
// for reading and never writes anything there (auth.json and every other file
// that is not `sessions/**/rollout-*.jsonl` are never opened). It reads only the
// structural fields of a row (timestamp, type, payload.type, rate_limits,
// session_meta id/cwd/originator/parent): message bodies are never copied.
//
// A scan runs OFF the probe tick (one background goroutine, at most one per
// CodexWallEvery, bounded by CodexWallDeadline); the tick publishes the cached
// result. Until the first scan finishes nothing is published (the controller
// reads absent, never "no walled threads").
//
// Facts (fixed vocabulary):
//
//	codexwall.state              observed | error
//	codexwall.reason             error only: timeout
//	codexwall.observed_at        RFC 3339 UTC, when the scan finished
//	codexwall.window_h           rollout mtime window in hours
//	codexwall.homes              Codex homes that exist on this host
//	codexwall.scanned            rollout files read
//	codexwall.unreadable         rollout files (or directories) that could not be read
//	codexwall.unreadable_reasons reason=count pairs, space separated (only when unreadable > 0)
//	codexwall.skipped_imported   converter rollouts skipped (not live Codex threads)
//	codexwall.files_capped       candidate files beyond the per-scan cap (only when > 0)
//	codexwall.agent_build        the agent's vcs.revision ("unknown" when absent)
//	codexwall.counts             stopped_at_wall=N walled_open=N wall_passed=N (before the row cap)
//	codexwall.truncated          rows beyond MaxCodexWallRows (only when > 0)
//	codexwall.t.<n>              one row per thread, space separated key=value, "-" is null:
//	                             thread home cwd parent state wall_at resets_at last_row_at life pct
//
// state of a row: stopped_at_wall | wall_passed | walled_open (see classify).
// Every published string is reduced to a safe character set so a row can
// always be split on spaces.
const (
	factCWState      = "codexwall.state"
	factCWReason     = "codexwall.reason"
	factCWObservedAt = "codexwall.observed_at"
	factCWWindow     = "codexwall.window_h"
	factCWHomes      = "codexwall.homes"
	factCWScanned    = "codexwall.scanned"
	factCWUnreadable = "codexwall.unreadable"
	factCWUnreadWhy  = "codexwall.unreadable_reasons"
	factCWImported   = "codexwall.skipped_imported"
	factCWCapped     = "codexwall.files_capped"
	factCWBuild      = "codexwall.agent_build"
	factCWCounts     = "codexwall.counts"
	factCWTruncated  = "codexwall.truncated"
	factCWRowPrefix  = "codexwall.t."

	// EnvCodexWallHomes overrides the default Codex home list: absolute paths (or
	// ~/ paths) separated by ":".
	EnvCodexWallHomes = "FLEET_CODEXWALL_HOMES"

	MaxCodexWallRows         = 40
	DefaultCodexWallWindow   = 48 * time.Hour
	DefaultCodexWallEvery    = 5 * time.Minute
	DefaultCodexWallDeadline = 20 * time.Second
	DefaultCodexWallMaxFiles = 200
	codexWallTailBytes       = 512 << 10
	codexWallMetaCap         = 4 << 20
	codexWallCwdMax          = 120

	// CodexWall thread states.
	CWStopped = "stopped_at_wall"
	CWOpen    = "walled_open"
	CWPassed  = "wall_passed"

	cwImported = "fleet_session_converter"
)

var cwUUIDRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// CodexWallOptions tune the codexwall collector (Options.CodexWall).
type CodexWallOptions struct {
	// Homes overrides the list (default: EnvCodexWallHomes, else ~/.codex and
	// every directory under ~/.codex-acct).
	Homes []string
	// Window is the rollout mtime window (default 48 h); MaxFiles caps the files
	// read per scan, newest first (default 200).
	Window   time.Duration
	MaxFiles int
	// Every is the minimum time between scans (default 5 min); Deadline bounds
	// one scan (default 20 s).
	Every    time.Duration
	Deadline time.Duration
	// Wait makes Collect wait (bounded by its context) for a running scan; the
	// one-shot probe sets it, the daemon does not.
	Wait bool
	// Cache keeps the last scan across Collect calls; nil means the package-wide
	// cache.
	Cache *CodexWallCache
	// Build overrides the vcs.revision read from the build info (tests).
	Build string
}

// CodexWallCache holds the facts of the last finished scan.
type CodexWallCache struct {
	mu       sync.Mutex
	facts    map[string]string
	at       time.Time
	have     bool
	inflight bool
	wg       sync.WaitGroup
	// files is the per-rollout parse cache kept across scans, keyed by path and
	// valid while the file's size and mtime are unchanged: a thread that stopped
	// at a wall is never written again, so after one read it costs a stat, and
	// the per-scan read cap (MaxFiles) only bounds files that are new or changed.
	files map[string]cwFileEntry
}

// cwFileEntry is one cached rollout read: the parse result (nil when status is
// not "") and the status readCodexWallFile returned.
type cwFileEntry struct {
	size   int64
	mtime  time.Time
	parsed *cwParsed
	status string
}

func (c *CodexWallCache) fileCache() map[string]cwFileEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.files
}

func (c *CodexWallCache) storeFiles(m map[string]cwFileEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files = m
}

var defaultCodexWallCache = &CodexWallCache{}

func (c *CodexWallCache) claim(now time.Time, every time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight || (c.have && now.Sub(c.at) < every) {
		return false
	}
	c.inflight = true
	return true
}

func (c *CodexWallCache) store(f map[string]string, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.facts, c.at, c.have, c.inflight = f, at, true, false
}

func (c *CodexWallCache) get() (map[string]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.facts, c.have
}

func collectCodexWall(ctx context.Context, src Source, o Options, now time.Time, facts map[string]string) {
	// Live host only (a captured tree is not this machine). Unlike gitsync this
	// runs no command, so --no-exec does not turn it off.
	if rs, ok := src.(RealSource); !ok || !(rs.Root == "" || rs.Root == "/") {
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
	runCodexWall(ctx, o.CodexWall, getenv, clock, now, facts)
}

func codexWallHomes(g CodexWallOptions, getenv func(string) string) []string {
	home := getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	list := g.Homes
	if len(list) == 0 {
		if v := strings.TrimSpace(getenv(EnvCodexWallHomes)); v != "" {
			list = strings.Split(v, ":")
		}
	}
	if len(list) == 0 && home != "" {
		list = append(list, filepath.Join(home, ".codex"))
		if ents, err := os.ReadDir(filepath.Join(home, ".codex-acct")); err == nil {
			for _, e := range ents {
				if e.IsDir() {
					list = append(list, filepath.Join(home, ".codex-acct", e.Name()))
				}
			}
		}
	}
	var out []string
	for _, p := range list {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(p, "~/"); ok && home != "" {
			p = filepath.Join(home, rest)
		}
		out = append(out, filepath.Clean(p))
	}
	return out
}

func runCodexWall(ctx context.Context, g CodexWallOptions, getenv func(string) string, clock func() time.Time, now time.Time, facts map[string]string) {
	cache := g.Cache
	if cache == nil {
		cache = defaultCodexWallCache
	}
	every := g.Every
	if every <= 0 {
		every = DefaultCodexWallEvery
	}
	deadline := g.Deadline
	if deadline <= 0 {
		deadline = DefaultCodexWallDeadline
	}
	if cache.claim(now, every) {
		homes := codexWallHomes(g, getenv)
		home := getenv("HOME")
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		cache.wg.Add(1)
		go func() {
			defer cache.wg.Done()
			sctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			start := clock().UTC()
			f, files := scanCodexWallCached(sctx, g, homes, home, start, cache.fileCache())
			f[factCWObservedAt] = clock().UTC().Format(time.RFC3339)
			cache.storeFiles(files) // kept even after a timeout, so the next scan continues
			cache.store(f, start)
		}()
	}
	if g.Wait {
		done := make(chan struct{})
		go func() { cache.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	if f, ok := cache.get(); ok {
		for k, v := range f {
			facts[k] = v
		}
	}
}

func cwBuild(g CodexWallOptions) string {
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

type cwFile struct {
	path, home string
	mtime      time.Time
	size       int64
}

// cwThread is one reported thread.
type cwThread struct {
	Thread, Home, Cwd, Parent string
	State, Life               string
	WallAt, LastRow           time.Time
	ResetsAt                  time.Time // zero: null
	Pct                       *float64
}

type cwScan struct {
	scanned, unreadable, imported int
	why                           map[string]int
}

func (s *cwScan) bad(reason string) {
	s.unreadable++
	s.why[reason]++
}

func scanCodexWall(ctx context.Context, g CodexWallOptions, homes []string, userHome string, now time.Time) map[string]string {
	f, _ := scanCodexWallCached(ctx, g, homes, userHome, now, nil)
	return f
}

// scanCodexWallCached is one scan with the per-file parse cache prev (nil: none).
// Candidates are taken newest first. A file whose size and mtime match its cache
// entry is classified from the entry without a read; MaxFiles caps only the
// files actually read, and a file over that cap is counted in files_capped (the
// list is then incomplete) and read on a later scan, when the files newer than
// it are cache hits. It returns the facts and the cache for the next scan
// (entries only for files seen this scan).
func scanCodexWallCached(ctx context.Context, g CodexWallOptions, homes []string, userHome string, now time.Time, prev map[string]cwFileEntry) (map[string]string, map[string]cwFileEntry) {
	next := map[string]cwFileEntry{}
	window := g.Window
	if window <= 0 {
		window = DefaultCodexWallWindow
	}
	maxFiles := g.MaxFiles
	if maxFiles <= 0 {
		maxFiles = DefaultCodexWallMaxFiles
	}
	sc := &cwScan{why: map[string]int{}}
	timedOut := false
	var cands []cwFile
	existing := 0
	cutoff := now.Add(-window)
	for _, h := range homes {
		fi, err := os.Stat(h)
		if err != nil || !fi.IsDir() {
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				sc.bad("home_unreadable")
			}
			continue
		}
		existing++
		root := filepath.Join(h, "sessions")
		werr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				timedOut = true
				return ctx.Err()
			}
			if err != nil {
				if p == root && errors.Is(err, fs.ErrNotExist) {
					return fs.SkipDir
				}
				sc.bad("dir_unreadable")
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			n := d.Name()
			if !strings.HasPrefix(n, "rollout-") || !strings.HasSuffix(n, ".jsonl") {
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil {
				sc.bad("stat_failed")
				return nil
			}
			if info.ModTime().Before(cutoff) {
				return nil
			}
			cands = append(cands, cwFile{path: p, home: filepath.Base(h), mtime: info.ModTime(), size: info.Size()})
			return nil
		})
		if werr != nil && ctx.Err() != nil {
			timedOut = true
			break
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].mtime.After(cands[j].mtime) })
	capped, reads := 0, 0
	var threads []cwThread
	for _, c := range cands {
		e, hit := prev[c.path]
		hit = hit && e.size == c.size && e.mtime.Equal(c.mtime)
		if !hit {
			if reads >= maxFiles {
				capped++
				continue
			}
			if ctx.Err() != nil {
				timedOut = true
				break
			}
			reads++
			p, st := readCodexWallFile(c)
			e = cwFileEntry{size: c.size, mtime: c.mtime, parsed: p, status: st}
		}
		next[c.path] = e
		sc.scanned++
		t, status := e.parsed, e.status
		var th *cwThread
		if status == "" {
			th, status = cwThreadFrom(t, c, userHome, now)
		}
		switch status {
		case "":
			if th != nil {
				threads = append(threads, *th)
			}
		case "imported":
			sc.imported++
		default:
			sc.bad(status)
		}
	}
	if timedOut { // count the files this scan never reached as capped too
		for _, c := range cands {
			if _, seen := next[c.path]; !seen {
				capped++
			}
		}
	}
	return codexWallFacts(g, sc, threads, existing, capped, window, timedOut), next
}

func codexWallFacts(g CodexWallOptions, sc *cwScan, threads []cwThread, homes, capped int, window time.Duration, timedOut bool) map[string]string {
	rank := map[string]int{CWStopped: 0, CWOpen: 1, CWPassed: 2}
	sort.SliceStable(threads, func(i, j int) bool {
		a, b := threads[i], threads[j]
		if rank[a.State] != rank[b.State] {
			return rank[a.State] < rank[b.State]
		}
		return a.WallAt.After(b.WallAt)
	})
	f := map[string]string{
		factCWState:      "observed",
		factCWWindow:     strconv.Itoa(int(window / time.Hour)),
		factCWHomes:      strconv.Itoa(homes),
		factCWScanned:    strconv.Itoa(sc.scanned),
		factCWUnreadable: strconv.Itoa(sc.unreadable),
		factCWImported:   strconv.Itoa(sc.imported),
		factCWBuild:      cwBuild(g),
	}
	if timedOut {
		f[factCWState], f[factCWReason] = "error", "timeout"
	}
	if sc.unreadable > 0 {
		keys := make([]string, 0, len(sc.why))
		for k := range sc.why {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+strconv.Itoa(sc.why[k]))
		}
		f[factCWUnreadWhy] = strings.Join(parts, " ")
	}
	if capped > 0 {
		f[factCWCapped] = strconv.Itoa(capped)
	}
	counts := map[string]int{}
	for _, t := range threads {
		counts[t.State]++
	}
	f[factCWCounts] = fmt.Sprintf("%s=%d %s=%d %s=%d", CWStopped, counts[CWStopped], CWOpen, counts[CWOpen], CWPassed, counts[CWPassed])
	for i, t := range threads {
		if i >= MaxCodexWallRows {
			f[factCWTruncated] = strconv.Itoa(len(threads) - MaxCodexWallRows)
			break
		}
		f[factCWRowPrefix+strconv.Itoa(i)] = t.entry()
	}
	return f
}

// cwSafe reduces s to the safe character set (hotSafe's plus "~") and caps it.
func cwSafe(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r == '.', r == '_', r == ':', r == '/', r == '@', r == '+', r == '-', r == '\\', r == '~':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= max {
			break
		}
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

func cwTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func (t cwThread) entry() string {
	pct := "-"
	if t.Pct != nil {
		pct = strconv.FormatFloat(*t.Pct, 'f', 1, 64)
	}
	parent := "-"
	if t.Parent != "" {
		parent = cwSafe(t.Parent, 80)
	}
	return "thread=" + cwSafe(t.Thread, 80) +
		" home=" + cwSafe(t.Home, 80) +
		" cwd=" + cwSafe(t.Cwd, codexWallCwdMax) +
		" parent=" + parent +
		" state=" + t.State +
		" wall_at=" + cwTime(t.WallAt) +
		" resets_at=" + cwTime(t.ResetsAt) +
		" last_row_at=" + cwTime(t.LastRow) +
		" life=" + t.Life +
		" pct=" + pct
}

// ---- one rollout ----

type cwMeta struct {
	Payload struct {
		ID           string `json:"id"`
		Cwd          string `json:"cwd"`
		Originator   string `json:"originator"`
		ParentThread string `json:"parent_thread_id"`
	} `json:"payload"`
	Type string `json:"type"`
}

// readCodexWallThread reads one rollout: the first line (meta, capped) and the
// last codexWallTailBytes. It returns (thread, "") for a reportable thread,
// (nil, "") for a readable one that is not walled, (nil, "imported") for a
// converter rollout, and (nil, reason) for an unreadable one.
func readCodexWallThread(c cwFile, userHome string, now time.Time) (*cwThread, string) {
	p, st := readCodexWallFile(c)
	if st != "" {
		return nil, st
	}
	return cwThreadFrom(p, c, userHome, now)
}

// cwParsed is the time-independent part of one rollout read (cached across
// scans); cwThreadFrom classifies it at a given now.
type cwParsed struct {
	id, cwd, parent string
	tail            *cwTail
}

// readCodexWallFile reads and parses one rollout. status is "" for a readable
// live-Codex rollout, "imported" for a converter rollout, else an unreadable
// reason; parsed is nil unless status is "".
func readCodexWallFile(c cwFile) (*cwParsed, string) {
	f, err := os.Open(c.path)
	if err != nil {
		return nil, "open_failed"
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, "stat_failed"
	}
	first, over, err := cwFirstLine(f)
	if err != nil {
		return nil, "read_failed"
	}
	if over {
		return nil, "meta_too_large"
	}
	var meta cwMeta
	if json.Unmarshal(first, &meta) != nil || meta.Type != "session_meta" {
		return nil, "bad_meta"
	}
	size := fi.Size()
	off := int64(0)
	if size > codexWallTailBytes {
		off = size - codexWallTailBytes
	}
	buf := make([]byte, size-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, "read_failed"
	}
	if off > 0 { // the first line of a mid-file read is partial
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			return nil, "tail_unparsable"
		}
		buf = buf[i+1:]
	}
	tl, ok := cwParseTail(buf)
	if !ok {
		return nil, "tail_unparsable"
	}
	if meta.Payload.Originator == cwImported && !tl.sawStarted {
		return nil, "imported"
	}
	id := meta.Payload.ID
	if id == "" {
		id = cwUUIDRe.FindString(filepath.Base(c.path))
	}
	if id == "" {
		return nil, "no_thread_id"
	}
	return &cwParsed{id: id, cwd: meta.Payload.Cwd, parent: meta.Payload.ParentThread, tail: tl}, ""
}

// cwThreadFrom classifies a parsed rollout at now: (thread, "") when it is
// reportable, (nil, "") when readable but not walled.
func cwThreadFrom(p *cwParsed, c cwFile, userHome string, now time.Time) (*cwThread, string) {
	if p == nil || p.tail == nil {
		return nil, "bad_meta"
	}
	tl, id := p.tail, p.id
	st, wallAt, resets, pct := tl.classify(now)
	if st == "" {
		return nil, ""
	}
	cwd := p.cwd
	if userHome != "" && (cwd == userHome || strings.HasPrefix(cwd, userHome+"/")) {
		cwd = "~" + strings.TrimPrefix(cwd, userHome)
	}
	if len(cwd) > codexWallCwdMax {
		cwd = cwd[:codexWallCwdMax]
	}
	return &cwThread{
		Thread: id, Home: c.home, Cwd: cwd, Parent: p.parent, State: st, Life: tl.life(),
		WallAt: wallAt, LastRow: tl.lastRow, ResetsAt: resets, Pct: pct,
	}, ""
}

// cwFirstLine reads the first line of f with a hard cap: over reports a first
// line larger than codexWallMetaCap (the line is then not returned).
func cwFirstLine(f *os.File) (line []byte, over bool, err error) {
	br := bufio.NewReaderSize(f, 64<<10)
	for {
		part, rerr := br.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > codexWallMetaCap {
			return nil, true, nil
		}
		switch {
		case rerr == nil, errors.Is(rerr, io.EOF):
			return line, false, nil
		case errors.Is(rerr, bufio.ErrBufferFull):
			continue
		default:
			return nil, false, rerr
		}
	}
}

// cwTurn is one turn of the tail: rows from a task_started to the next one. The
// first turn (index 0) is whatever began before the tail window.
type cwTurn struct {
	wallAt   time.Time // timestamp of the first wall row of this turn
	wallSeq  int
	resets   time.Time
	pct      *float64
	hasWall  bool
	endSeq   int // sequence number of the first turn-ending row after the wall row; -1 none
	ended    bool
	endEvent string
}

type cwTail struct {
	turns      []*cwTurn
	sawStarted bool
	lastRow    time.Time
	lastEvent  string // task_started | task_complete | turn_aborted | error | ""
}

func (t *cwTail) life() string {
	switch t.lastEvent {
	case "task_started":
		return "started"
	case "task_complete":
		return "complete"
	case "turn_aborted":
		return "aborted"
	}
	return "unknown"
}

// cwTS reads the leading {"timestamp":"..." of a line without a full parse.
func cwTS(line []byte) (time.Time, bool) {
	const p = `{"timestamp":"`
	if !bytes.HasPrefix(line, []byte(p)) {
		return time.Time{}, false
	}
	rest := line[len(p):]
	i := bytes.IndexByte(rest, '"')
	if i < 0 || i > 40 {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, string(rest[:i]))
	return t, err == nil
}

// cwFindRateLimits returns every map stored under a "rate_limits" key at any
// depth (bounded), like the census reader.
func cwFindRateLimits(v any) []map[string]any {
	var out []map[string]any
	type item struct {
		v any
		d int
	}
	stack := []item{{v, 0}}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur.d > 40 {
			continue
		}
		switch x := cur.v.(type) {
		case map[string]any:
			for k, c := range x {
				if m, ok := c.(map[string]any); ok && k == "rate_limits" {
					out = append(out, m)
				}
				switch c.(type) {
				case map[string]any, []any:
					stack = append(stack, item{c, cur.d + 1})
				}
			}
		case []any:
			for _, c := range x {
				switch c.(type) {
				case map[string]any, []any:
					stack = append(stack, item{c, cur.d + 1})
				}
			}
		}
	}
	return out
}

// cwWallReading classifies one rate_limits record: wall is true when its primary
// limit is at 100 % or above, or it has no numeric primary reading and credits
// report none (has_credits false, unlimited not true). pct and resets come from
// a numeric primary; a missing or implausible resets_at is the zero time.
func cwWallReading(rl map[string]any) (wall bool, pct *float64, resets time.Time) {
	hasPrimary := false
	if prim, ok := rl["primary"].(map[string]any); ok {
		if p, ok := prim["used_percent"].(float64); ok {
			hasPrimary = true
			pp := p
			pct = &pp
			wall = p >= 100
		}
		if r, ok := prim["resets_at"].(float64); ok && r >= 1e9 && r < 4e9 {
			resets = time.Unix(int64(r), 0).UTC()
		}
	}
	// A wall carried by the secondary (longer) window alone: when the primary
	// is not at 100 %, a secondary at 100 % or above walls the thread, and pct
	// and resets come from the secondary (the window that has to reset).
	if sec, ok := rl["secondary"].(map[string]any); ok && !wall {
		if p, ok := sec["used_percent"].(float64); ok && p >= 100 {
			wall = true
			pp := p
			pct = &pp
			resets = time.Time{}
			if r, ok := sec["resets_at"].(float64); ok && r >= 1e9 && r < 4e9 {
				resets = time.Unix(int64(r), 0).UTC()
			}
		}
	}
	if !hasPrimary {
		if cr, ok := rl["credits"].(map[string]any); ok {
			if hc, ok := cr["has_credits"].(bool); ok && !hc {
				if ul, ok := cr["unlimited"].(bool); !(ok && ul) {
					wall = true
				}
			}
		}
	}
	return wall, pct, resets
}

// cwParseTail walks the complete lines of buf in order. ok is false when the
// tail held event or rate_limits rows but none parsed, which is unreadable, never "not walled".
func cwParseTail(buf []byte) (*cwTail, bool) {
	t := &cwTail{turns: []*cwTurn{{endSeq: -1}}}
	cands, bad, seq := 0, 0, 0
	for _, line := range bytes.Split(buf, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		ts, hasTS := cwTS(line)
		if hasTS {
			t.lastRow = ts
		}
		isEvent := bytes.Contains(line, []byte(`"event_msg"`))
		isRL := bytes.Contains(line, []byte(`"rate_limits"`))
		if !isEvent && !isRL {
			continue
		}
		cands++
		var o map[string]any
		if json.Unmarshal(line, &o) != nil {
			bad++
			continue
		}
		seq++
		if !hasTS {
			if s, ok := o["timestamp"].(string); ok {
				if pt, err := time.Parse(time.RFC3339Nano, s); err == nil {
					ts, hasTS = pt, true
					t.lastRow = pt
				}
			}
		}
		cur := t.turns[len(t.turns)-1]
		if o["type"] == "event_msg" {
			if p, ok := o["payload"].(map[string]any); ok {
				switch pt, _ := p["type"].(string); pt {
				case "task_started":
					t.sawStarted = true
					t.turns = append(t.turns, &cwTurn{endSeq: -1})
					cur = t.turns[len(t.turns)-1]
					t.lastEvent = pt
				case "task_complete", "turn_aborted", "error":
					t.lastEvent = pt
					if cur.hasWall && cur.endSeq < 0 {
						cur.endSeq, cur.ended, cur.endEvent = seq, true, pt
					}
				}
			}
		}
		if isRL {
			for _, rl := range cwFindRateLimits(o) {
				wall, pct, resets := cwWallReading(rl)
				if !wall {
					continue
				}
				if !cur.hasWall {
					cur.hasWall, cur.wallAt, cur.wallSeq = true, ts, seq
					cur.pct = pct
				}
				if !resets.IsZero() {
					cur.resets = resets
				}
			}
		}
	}
	if cands > 0 && bad == cands {
		return nil, false
	}
	return t, true
}

// classify decides the thread's wall state from the last turn that carries a
// wall reading. It reports a thread only when that turn is the last turn (no
// task_started after the wall row):
//
//	walled_open     the turn has not ended
//	stopped_at_wall the turn ended (task_complete, turn_aborted or error) after
//	                the wall row, and resets_at is unknown or in the future
//	wall_passed     as above but resets_at is already past (resumable now)
//
// Anything else returns "" (counted by the caller as scanned, not reported).
func (t *cwTail) classify(now time.Time) (state string, wallAt, resets time.Time, pct *float64) {
	last := t.turns[len(t.turns)-1]
	if !last.hasWall {
		return "", time.Time{}, time.Time{}, nil
	}
	if !last.ended {
		return CWOpen, last.wallAt, last.resets, last.pct
	}
	if !last.resets.IsZero() && !last.resets.After(now) {
		return CWPassed, last.wallAt, last.resets, last.pct
	}
	return CWStopped, last.wallAt, last.resets, last.pct
}
