// Package hostfence is the single source of truth for the host-name prefixes
// the mesh must never route to, probe or dial (the mesh-side host exclusion).
//
// The list has two parts: a short built-in generic list that ships with the
// source, and the deployment's own prefixes, supplied by configuration:
//
//   - FLEET_EXCLUDED_HOST_PREFIXES: prefixes separated by commas or white space;
//   - FLEET_EXCLUDED_HOST_PREFIXES_FILE: a file with one prefix per line; blank
//     lines and text after # are ignored. The last non-blank line must be
//     exactly "# end" and the file must end with a newline, so a truncated
//     file is refused instead of read as a shorter list. A leading UTF-8 byte
//     order mark and CRLF line ends are accepted.
//
// Both are merged with the built-in list; configuration can only add. If a
// file is named but cannot be read, is too large, holds no prefix, or any
// entry is malformed, Prefixes returns the built-in list together with an
// error, and every caller must then treat all hosts as excluded. There is no
// path that falls back to "no exclusions".
package hostfence

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	// EnvPrefixes lists extra excluded host prefixes inline.
	EnvPrefixes = "FLEET_EXCLUDED_HOST_PREFIXES"
	// EnvPrefixesFile names a file of extra excluded host prefixes.
	EnvPrefixesFile = "FLEET_EXCLUDED_HOST_PREFIXES_FILE"

	// EndMarker must be the last non-blank line of an exclusion file, and the
	// file must end with a newline, so a truncated copy is never read as a
	// shorter list.
	EndMarker = "# end"

	maxFileBytes = 64 << 10
)

// builtin is the generic list. "teammate-host" is a neutral placeholder for
// the fenced machines of other people; a deployment adds its real names by
// configuration.
var builtin = []string{
	"home-pc",
	"laptop-2",
	"laptop-1",
	"fenced-host",
	"finance-pc",
	"teammate-host",
	"node-7",
	"node-8",
	"restricted-u1",
	"restricted-u2",
}

var entryRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Builtin returns a copy of the built-in generic prefixes.
func Builtin() []string { return append([]string(nil), builtin...) }

type state struct {
	prefixes   []string
	err        error
	configured bool
}

var (
	mu     sync.Mutex
	cached *state
)

// Reload drops the cached result so the next call reads the environment and
// the file again. A long-running process reads once; tests call Reload after
// changing the environment.
func Reload() {
	mu.Lock()
	cached = nil
	mu.Unlock()
}

func current() *state {
	mu.Lock()
	defer mu.Unlock()
	if cached == nil {
		cached = load(os.Getenv)
	}
	return cached
}

// Prefixes returns the merged, sorted prefix list. On a configuration error
// it returns the built-in list and the error; the caller must fail closed.
func Prefixes() ([]string, error) {
	s := current()
	return append([]string(nil), s.prefixes...), s.err
}

// Configured reports whether the deployment supplied any configuration.
func Configured() bool { return current().configured }

// Validate returns the configuration error, if any; for startup checks.
func Validate() error { return current().err }

func load(getenv func(string) string) *state {
	set := map[string]bool{}
	for _, p := range builtin {
		set[p] = true
	}
	finish := func(err error, configured bool) *state {
		out := make([]string, 0, len(set))
		for p := range set {
			out = append(out, p)
		}
		sort.Strings(out)
		return &state{prefixes: out, err: err, configured: configured}
	}
	inline := strings.TrimSpace(getenv(EnvPrefixes))
	file := strings.TrimSpace(getenv(EnvPrefixesFile))
	configured := inline != "" || file != ""
	if inline != "" {
		fields := strings.FieldsFunc(inline, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
		})
		if len(fields) == 0 {
			return finish(fmt.Errorf("%s is set but names no prefix", EnvPrefixes), configured)
		}
		for _, f := range fields {
			e, err := entry(f)
			if err != nil {
				return finish(fmt.Errorf("%s: %w", EnvPrefixes, err), configured)
			}
			set[e] = true
		}
	}
	if file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return finish(fmt.Errorf("%s: cannot read exclusion file: %w", EnvPrefixesFile, err), configured)
		}
		if len(raw) > maxFileBytes {
			return finish(fmt.Errorf("%s: exclusion file larger than %d bytes", EnvPrefixesFile, maxFileBytes), configured)
		}
		text := strings.ReplaceAll(strings.TrimPrefix(string(raw), "\ufeff"), "\r\n", "\n")
		if !strings.HasSuffix(text, "\n") {
			return finish(fmt.Errorf("%s: exclusion file does not end with a newline (cut off?)", EnvPrefixesFile), configured)
		}
		lines := strings.Split(text, "\n")
		last := ""
		for _, l := range lines {
			if t := strings.TrimSpace(l); t != "" {
				last = t
			}
		}
		if last != EndMarker {
			return finish(fmt.Errorf("%s: exclusion file is missing its closing line %q as the last non-blank line (cut off?)", EnvPrefixesFile, EndMarker), configured)
		}
		n := 0
		for i, line := range lines {
			if c := strings.Index(line, "#"); c >= 0 {
				line = line[:c]
			}
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			e, err := entry(line)
			if err != nil {
				return finish(fmt.Errorf("%s: line %d: %w", EnvPrefixesFile, i+1, err), configured)
			}
			set[e] = true
			n++
		}
		if n == 0 {
			return finish(fmt.Errorf("%s: exclusion file holds no prefix", EnvPrefixesFile), configured)
		}
	}
	return finish(nil, configured)
}

func entry(raw string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(raw))
	if !entryRE.MatchString(e) {
		return "", fmt.Errorf("malformed prefix (want lower-case letters, digits, '.', '_' or '-', at most 63 characters)")
	}
	return e, nil
}
