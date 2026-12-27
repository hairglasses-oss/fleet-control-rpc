package probe

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tool capability facts. For each agent CLI in ToolNames the probe
// publishes:
//
//	tool.<name>.present     yes | no | unknown
//	tool.<name>.version     first version token of `<bin> --version`; set only
//	                        when present=yes and the output parsed
//	tool.<name>.headless    yes | no | unknown: the tool's headless marker
//	                        appears in `<bin> --help` (claude, agy: --print;
//	                        codex: the exec subcommand; cline: --yolo)
//	tool.<name>.checked_at  RFC 3339 UTC time --version and --help last ran for
//	                        the binary now on disk (cached results keep it)
//
// The controller re-validates every value (internal/controller/api/toolcaps.go).
// Only `--version` and `--help` are ever run, each under ToolCapsCmdTimeout, and
// only when the resolved binary changed (path, size, mtime) or its cached
// result is older than ToolCapsTTL (ToolCapsFailTTL after a failed run), so the
// 60 s probe tick does not start four CLIs every minute. Output is parsed here
// and goes no further: no help text, path or argv is published.
//
// Canary (agy only). `agy models` is an authenticated listing that
// generates nothing, so it shows whether this host's Google lane can serve
// the fleet default model without spending a turn. It runs at most every
// ToolCanaryTTL (ToolCapsFailTTL after a failure) and publishes:
//
//	tool.agy.canary         ok | fail
//	tool.agy.canary_at      RFC 3339 UTC time the canary last ran
//	tool.agy.canary_reason  on fail: auth | quota | network | no-models | other
//	tool.agy.models         number of models the account lists (ok only)
//	tool.agy.default_model  yes | no: AgyDefaultModel is among them (ok only)
//
// A second canary, for codex, asks the launcher's read-only usage gate
// whether the Codex account is walled (see codexcanary.go); its keys are
// tool.codex.canary|canary_at|canary_reason|canary_resets_at and nothing is
// published when the gate cannot decide.
//
// The agy CLI has no auth-status command and its settings.json carries no
// auth-type key (Observed), so the account class is observed by
// what it serves, not read from configuration.
const (
	ToolCapsTTL        = 6 * time.Hour
	ToolCapsFailTTL    = 10 * time.Minute
	ToolCapsCmdTimeout = 5 * time.Second

	ToolYes     = "yes"
	ToolNo      = "no"
	ToolUnknown = "unknown"

	maxToolCapsCache = 64 << 10

	ToolCanaryTTL     = time.Hour
	ToolCanaryTimeout = 10 * time.Second
	// AgyDefaultModel is the fleet Gemini default (place.AgyModel).
	AgyDefaultModel = "gemini-4-carbon-high"

	CanaryOK   = "ok"
	CanaryFail = "fail"
)

// toolCanaryArgs names the tools that have a canary and its argv.
var toolCanaryArgs = map[string][]string{"agy": {"models"}}

// agyModelLineRE is one `agy models` row: "<id>\t<label>".
var agyModelLineRE = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]{0,79})\t`)

// canaryReasonRE classifies a failed canary's own text, first match wins.
var canaryReasonRE = []struct {
	reason string
	re     *regexp.Regexp
}{
	{"auth", regexp.MustCompile(`(?i)unauthori[sz]ed|unauthenticated|\b401\b|\b403\b|log ?in|sign ?in|credential|auth`)},
	{"quota", regexp.MustCompile(`(?i)quota|rate.?limit|\b429\b|exhausted|resource_exhausted`)},
	{"network", regexp.MustCompile(`(?i)network|dial |timeout|timed out|connection|no such host|unreachable`)},
}

// ToolNames is the fixed tool vocabulary, in publication order.
var ToolNames = []string{"claude", "codex", "agy", "cline"}

// toolHeadlessRE is the per-tool marker in --help output.
var toolHeadlessRE = map[string]*regexp.Regexp{
	"claude": regexp.MustCompile(`--print\b`),
	"codex":  regexp.MustCompile(`(?m)^\s+exec\s`),
	"agy":    regexp.MustCompile(`--print\b`),
	"cline":  regexp.MustCompile(`--yolo\b`),
}

// toolVersionRE finds the first version token, e.g. "2.1.323 (Claude Code)",
// "codex-cli 0.167.2", "3.0.74".
var toolVersionRE = regexp.MustCompile(`(?:^|[^0-9A-Za-z_.])v?(\d+\.\d+(?:\.\d+)?(?:-[0-9A-Za-z.]+)?)`)

// ToolVersionValueRE bounds a published version (shared with the controller's
// copy of the rule).
var ToolVersionValueRE = regexp.MustCompile(`^[0-9][0-9A-Za-z.+-]{0,31}$`)

// DefaultToolCapsCachePath is $XDG_CACHE_HOME/fleet-host-probe/toolcaps.json,
// else ~/.cache/...; empty when neither is known.
func DefaultToolCapsCachePath(getenv func(string) string) string {
	if x := getenv("XDG_CACHE_HOME"); x != "" {
		return filepath.Join(x, "fleet-host-probe", "toolcaps.json")
	}
	if h := getenv("HOME"); h != "" {
		return filepath.Join(h, ".cache", "fleet-host-probe", "toolcaps.json")
	}
	return ""
}

// toolSearchDirs is o.ToolDirs, else $HOME/.local/bin (where the fleet
// launchers live; the agent unit's PATH does not include it), then $PATH, then
// /usr/local/bin and /usr/bin. Relative and duplicate entries are dropped.
func toolSearchDirs(o Options) []string {
	var dirs []string
	if len(o.ToolDirs) > 0 {
		dirs = append(dirs, o.ToolDirs...)
	} else {
		if h := o.getenv("HOME"); h != "" {
			dirs = append(dirs, filepath.Join(h, ".local", "bin"))
		}
		dirs = append(dirs, filepath.SplitList(o.getenv("PATH"))...)
		dirs = append(dirs, "/usr/local/bin", "/usr/bin")
	}
	seen := map[string]bool{}
	out := dirs[:0:0]
	for _, d := range dirs {
		if d == "" || !filepath.IsAbs(d) {
			continue
		}
		d = filepath.Clean(d)
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// resolveTool finds name in dirs: the first regular, executable file (after
// symlinks). present is unknown when src cannot stat or a stat failed for a
// reason other than "does not exist" before any hit.
func resolveTool(src Source, dirs []string, name string) (path string, fi os.FileInfo, present string) {
	sawErr := false
	for _, d := range dirs {
		p := filepath.Join(d, name)
		st, ok, err := statOf(src, p)
		if !ok {
			return "", nil, ToolUnknown
		}
		switch {
		case err == nil:
			if st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
				return p, st, ToolYes
			}
		case errors.Is(err, fs.ErrNotExist):
		default:
			sawErr = true
		}
	}
	if sawErr {
		return "", nil, ToolUnknown
	}
	return "", nil, ToolNo
}

// toolCapsParser names the parsing rules; it is part of every cache key, so a
// build that parses differently ignores entries an older build cached for the
// same binary instead of re-publishing their values. Bump it whenever
// parseToolVersion, the headless markers or the read order change.
// (v2: stdout first, JSON log and clock-time tokens skipped; a v1
// entry kept studio-host-6's agy version at "36.852017589-08" after the fix
// had been deployed.)
const toolCapsParser = "v2"

// toolCapEntry is one cached --version/--help result.
type toolCapEntry struct {
	Key      string    `json:"key"` // parser|path|size|mtime_ns
	At       time.Time `json:"at"`
	OK       bool      `json:"ok"` // --version parsed
	Version  string    `json:"version,omitempty"`
	Headless string    `json:"headless"`
	// Canary; zero CanaryAt means it never ran for this binary.
	CanaryAt     time.Time `json:"canary_at,omitempty"`
	Canary       string    `json:"canary,omitempty"`
	CanaryReason string    `json:"canary_reason,omitempty"`
	Models       int       `json:"models,omitempty"`
	DefaultModel string    `json:"default_model,omitempty"`
	// Codex canary: the primary reset of a walled account (RFC 3339 UTC)
	// and the last undecided (UNKNOWN) attempt, which publishes nothing but
	// throttles the next run to ToolCapsFailTTL.
	CanaryResetsAt string    `json:"canary_resets_at,omitempty"`
	CanaryTryAt    time.Time `json:"canary_try_at,omitempty"`
}

func (e toolCapEntry) canaryFresh(now time.Time) bool {
	if e.CanaryAt.IsZero() || e.CanaryAt.After(now) {
		return false
	}
	ttl := ToolCanaryTTL
	if e.Canary != CanaryOK {
		ttl = ToolCapsFailTTL
	}
	return now.Sub(e.CanaryAt) < ttl
}

func (e toolCapEntry) fresh(key string, now time.Time) bool {
	if e.Key != key || e.At.IsZero() || e.At.After(now) {
		return false
	}
	ttl := ToolCapsTTL
	if !e.OK || e.Headless == ToolUnknown {
		ttl = ToolCapsFailTTL
	}
	return now.Sub(e.At) < ttl
}

var (
	toolCapsMu  sync.Mutex
	toolCapsMem = map[string]map[string]toolCapEntry{} // cache path -> tool -> entry
)

func readToolCapsCache(path string) map[string]toolCapEntry {
	out := map[string]toolCapEntry{}
	if path == "" {
		return out
	}
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() || fi.Size() > maxToolCapsCache {
		return out
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) > maxToolCapsCache {
		return out
	}
	var m map[string]toolCapEntry
	if json.Unmarshal(b, &m) != nil {
		return out
	}
	for k, e := range m {
		if _, known := toolHeadlessRE[k]; !known {
			continue
		}
		if e.Version != "" && !ToolVersionValueRE.MatchString(e.Version) {
			e.Version, e.OK = "", false
		}
		switch e.Headless {
		case ToolYes, ToolNo, ToolUnknown:
		default:
			e.Headless = ToolUnknown
		}
		if !validCanary(k, e) {
			e.CanaryAt, e.Canary, e.CanaryReason, e.Models, e.DefaultModel, e.CanaryResetsAt = time.Time{}, "", "", 0, "", ""
		}
		out[k] = e
	}
	return out
}

func writeToolCapsCache(path string, m map[string]toolCapEntry) {
	if path == "" {
		return
	}
	b, err := json.Marshal(m)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".toolcaps-*.tmp") // 0600
	if err != nil {
		return
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

// parseToolVersion returns the first version token in out. Structured log
// lines (a line starting with "{" or "[") are skipped: a fleet launcher may log
// JSON such as {"time":"2026-11-13T08:08:54.209952465-08:00",...} to stderr
// before the tool prints its version, and the timestamp would otherwise parse
// as "36.852017589-08" (seen on studio-host-6, agy launcher).
func parseToolVersion(out []byte) (string, bool) {
	for _, line := range strings.Split(string(out), "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
			continue
		}
		for _, m := range toolVersionRE.FindAllStringSubmatchIndex(line, -1) {
			v := line[m[2]:m[3]]
			// A token followed by ':' is part of a clock time
			// (08:08:54.209952465-08:00), never a version.
			if m[3] < len(line) && line[m[3]] == ':' {
				continue
			}
			if ToolVersionValueRE.MatchString(v) {
				return v, true
			}
		}
	}
	return "", false
}

// runToolCaps runs `<path> --version` and `<path> --help`, each bounded. The
// version is read from stdout first; only when stdout carries none is the
// command re-read with stderr included (a tool that prints its version to
// stderr), so launcher log noise on stderr cannot shadow the real version.
func runToolCaps(ctx context.Context, src Source, name, path string) (version string, ok bool, headless string) {
	headless = ToolUnknown
	vctx, cancel := context.WithTimeout(ctx, ToolCapsCmdTimeout)
	out, err := src.Run(vctx, path, "--version")
	if err == nil {
		version, ok = parseToolVersion(out)
	}
	if !ok && vctx.Err() == nil {
		if _, can := src.(CombinedRunner); can {
			if out, err := runCombined(vctx, src, path, "--version"); err == nil {
				version, ok = parseToolVersion(out)
			}
		}
	}
	cancel()
	hctx, cancel := context.WithTimeout(ctx, ToolCapsCmdTimeout)
	help, err := runCombined(hctx, src, path, "--help")
	cancel()
	if err == nil && len(strings.TrimSpace(string(help))) > 0 {
		headless = ToolNo
		if toolHeadlessRE[name].Match(help) {
			headless = ToolYes
		}
	}
	return version, ok, headless
}

func validCanary(name string, e toolCapEntry) bool {
	if e.CanaryAt.IsZero() {
		return true
	}
	switch name {
	case "codex":
		switch e.Canary {
		case CanaryOK:
			return e.CanaryReason == "" && e.CanaryResetsAt == "" && e.Models == 0 && e.DefaultModel == ""
		case CanaryFail:
			if e.CanaryResetsAt != "" {
				if _, err := time.Parse(time.RFC3339, e.CanaryResetsAt); err != nil {
					return false
				}
			}
			return e.CanaryReason == codexCanaryReason && e.Models == 0 && e.DefaultModel == ""
		}
		return false
	case "agy":
	default:
		return false
	}
	if e.CanaryResetsAt != "" {
		return false
	}
	switch {
	case e.Canary == CanaryOK:
		return e.CanaryReason == "" && e.Models > 0 && e.Models < 10000 && (e.DefaultModel == ToolYes || e.DefaultModel == ToolNo)
	case e.Canary == CanaryFail:
		return e.Models == 0 && e.DefaultModel == "" && validCanaryReason(e.CanaryReason)
	}
	return false
}

func validCanaryReason(r string) bool {
	switch r {
	case "auth", "quota", "network", "no-models", "other":
		return true
	}
	return false
}

// runToolCanary runs the tool's canary (stdout and stderr together, bounded).
// done is false when the probe's own deadline cut it short: nothing is cached.
func runToolCanary(ctx context.Context, src Source, path string, args []string) (canary, reason string, models int, def string, done bool) {
	cctx, cancel := context.WithTimeout(ctx, ToolCanaryTimeout)
	defer cancel()
	out, err := runCombined(cctx, src, path, args...)
	if ctx.Err() != nil {
		return "", "", 0, "", false
	}
	def = ToolNo
	var text []string
	for _, line := range strings.Split(string(out), "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
			continue // launcher JSON log lines
		}
		text = append(text, line)
		if m := agyModelLineRE.FindStringSubmatch(line); m != nil {
			models++
			if m[1] == AgyDefaultModel {
				def = ToolYes
			}
		}
	}
	if err == nil && models > 0 {
		return CanaryOK, "", models, def, true
	}
	if err == nil {
		return CanaryFail, "no-models", 0, "", true
	}
	msg := strings.Join(text, "\n") + "\n" + err.Error()
	if cctx.Err() != nil {
		return CanaryFail, "network", 0, "", true
	}
	for _, c := range canaryReasonRE {
		if c.re.MatchString(msg) {
			return CanaryFail, c.reason, 0, "", true
		}
	}
	return CanaryFail, "other", 0, "", true
}

// collectToolCaps adds the tool.* facts. It never touches a label, the seats
// or Errors.
func collectToolCaps(ctx context.Context, src Source, o Options, now time.Time, facts map[string]string) {
	dirs := toolSearchDirs(o)
	cachePath := o.ToolCapsCache
	toolCapsMu.Lock()
	defer toolCapsMu.Unlock()
	mem, ok := toolCapsMem[cachePath]
	if !ok {
		mem = readToolCapsCache(cachePath)
		toolCapsMem[cachePath] = mem
	}
	dirty := false
	for _, name := range ToolNames {
		prefix := "tool." + name + "."
		path, fi, present := resolveTool(src, dirs, name)
		facts[prefix+"present"] = present
		if present != ToolYes {
			continue
		}
		key := toolCapsParser + "|" + path + "|" + strconv.FormatInt(fi.Size(), 10) + "|" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
		e, hit := mem[name]
		if !hit || !e.fresh(key, now) {
			v, vok, h := runToolCaps(ctx, src, name, path)
			if ctx.Err() != nil {
				// The probe's own deadline cut the run short: say nothing
				// beyond presence and do not cache a failure it did not see.
				facts[prefix+"headless"] = ToolUnknown
				continue
			}
			e = toolCapEntry{Key: key, At: now.UTC(), OK: vok, Version: v, Headless: h}
			mem[name] = e
			dirty = true
		}
		if e.OK && e.Version != "" {
			facts[prefix+"version"] = e.Version
		}
		facts[prefix+"headless"] = e.Headless
		facts[prefix+"checked_at"] = e.At.UTC().Format(time.RFC3339)
		// The canary runs only for a CLI whose own --help worked: a broken
		// install already reads headless unknown, and a canary would add noise.
		if name == "codex" {
			// Needs only presence (the launcher's --help may not show the
			// marker). Only a fresh, affirmative result is published.
			var changed bool
			if e, changed = codexCanaryStep(ctx, src, o, now, path, e); changed {
				mem[name] = e
				dirty = true
			}
			if e.canaryFresh(now) {
				facts[prefix+"canary"] = e.Canary
				facts[prefix+"canary_at"] = e.CanaryAt.UTC().Format(time.RFC3339)
				if e.Canary == CanaryFail {
					facts[prefix+"canary_reason"] = e.CanaryReason
					if e.CanaryResetsAt != "" {
						facts[prefix+"canary_resets_at"] = e.CanaryResetsAt
					}
				}
			}
		} else if args, ok := toolCanaryArgs[name]; ok && e.Headless == ToolYes {
			if !e.canaryFresh(now) {
				c, why, n, def, done := runToolCanary(ctx, src, path, args)
				if done {
					e.CanaryAt, e.Canary, e.CanaryReason, e.Models, e.DefaultModel = now.UTC(), c, why, n, def
					mem[name] = e
					dirty = true
				}
			}
			if !e.CanaryAt.IsZero() {
				facts[prefix+"canary"] = e.Canary
				facts[prefix+"canary_at"] = e.CanaryAt.UTC().Format(time.RFC3339)
				if e.Canary == CanaryOK {
					facts[prefix+"models"] = strconv.Itoa(e.Models)
					facts[prefix+"default_model"] = e.DefaultModel
				} else {
					facts[prefix+"canary_reason"] = e.CanaryReason
				}
			}
		}
	}
	if dirty {
		writeToolCapsCache(cachePath, mem)
	}
}
