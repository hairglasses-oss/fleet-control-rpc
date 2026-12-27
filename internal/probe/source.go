// Package probe derives the fleet resource-class labels and the seat count of
// one host, read-only. Every collector reads through Source so the same code
// runs against the live host and against fixture trees under testdata/.
package probe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ErrNoExec is returned by a Source that refuses to run commands.
var ErrNoExec = errors.New("command execution disabled")

// Source is the only way a collector touches the host.
type Source interface {
	// ReadFile reads a path such as /proc/meminfo. Fixture sources map the
	// path under their root; paths are always given absolute.
	ReadFile(path string) ([]byte, error)
	// Glob expands an absolute pattern such as /sys/class/power_supply/BAT*.
	Glob(pattern string) ([]string, error)
	// Run executes a command and returns combined stdout. A fixture source
	// serves cmd/<name>[.<arg0>].out and returns an error when a matching
	// .err file exists or no fixture is present.
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// RealSource reads the live host. Root is normally "/"; setting it lets the
// same type serve a captured tree (used by --root).
type RealSource struct {
	Root    string
	NoExec  bool
	Timeout time.Duration
}

func (s RealSource) path(p string) string {
	if s.Root == "" || s.Root == "/" {
		return p
	}
	return filepath.Join(s.Root, p)
}

func (s RealSource) ReadFile(p string) ([]byte, error) { return os.ReadFile(s.path(p)) }

func (s RealSource) Glob(pattern string) ([]string, error) {
	m, err := filepath.Glob(s.path(pattern))
	if err != nil || s.Root == "" || s.Root == "/" {
		return m, err
	}
	out := make([]string, 0, len(m))
	for _, p := range m {
		out = append(out, "/"+strings.TrimPrefix(strings.TrimPrefix(p, s.Root), "/"))
	}
	return out, nil
}

func (s RealSource) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return s.run(ctx, false, name, args...)
}

// CombinedRunner is the optional side of a Source that returns stdout and
// stderr together, for CLIs that print --help or --version to stderr (agy
// does). A Source without it is used through Run.
type CombinedRunner interface {
	RunCombined(ctx context.Context, name string, args ...string) ([]byte, error)
}

// RunCombined is Run with stderr appended to the output.
func (s RealSource) RunCombined(ctx context.Context, name string, args ...string) ([]byte, error) {
	return s.run(ctx, true, name, args...)
}

func (s RealSource) run(ctx context.Context, combined bool, name string, args ...string) ([]byte, error) {
	if s.NoExec || (s.Root != "" && s.Root != "/") {
		// A captured tree may carry cmd/ fixtures; serve them so --root runs
		// reproduce a host without executing anything.
		if s.Root != "" && s.Root != "/" {
			return FixtureSource{Dir: s.Root}.Run(ctx, name, args...)
		}
		return nil, ErrNoExec
	}
	t := s.Timeout
	if t == 0 {
		t = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if combined {
		return cmd.CombinedOutput()
	}
	return cmd.Output()
}

// runCombined uses src's CombinedRunner when it has one, else Run.
func runCombined(ctx context.Context, src Source, name string, args ...string) ([]byte, error) {
	if c, ok := src.(CombinedRunner); ok {
		return c.RunCombined(ctx, name, args...)
	}
	return src.Run(ctx, name, args...)
}

// FixtureSource serves a testdata tree: files under Dir mirror absolute paths
// (Dir/proc/meminfo), commands come from Dir/cmd/<name>[.<arg0>].out.
type FixtureSource struct{ Dir string }

func (f FixtureSource) ReadFile(p string) ([]byte, error) {
	return os.ReadFile(filepath.Join(f.Dir, p))
}

func (f FixtureSource) Glob(pattern string) ([]string, error) {
	m, err := filepath.Glob(filepath.Join(f.Dir, pattern))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(m))
	for _, p := range m {
		rel, _ := filepath.Rel(f.Dir, p)
		out = append(out, "/"+rel)
	}
	return out, nil
}

func (f FixtureSource) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	base := filepath.Base(name)
	cands := []string{base}
	if len(args) > 0 {
		cands = append([]string{base + "." + sanitize(args[0])}, cands...)
	}
	for _, c := range cands {
		if _, err := os.Stat(filepath.Join(f.Dir, "cmd", c+".err")); err == nil {
			return nil, errors.New("fixture: " + c + " fails")
		}
		if b, err := os.ReadFile(filepath.Join(f.Dir, "cmd", c+".out")); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("fixture: no command fixture for " + base)
}

func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '/' || r == ' ' {
			return '_'
		}
		return r
	}, s)
}

// Statter is the optional metadata side of a Source: collectors that only need
// existence, mtime or owner (never contents) use it through statOf. A Source
// that does not implement it makes those facts unobservable, never wrong.
type Statter interface {
	Stat(path string) (os.FileInfo, error)
}

// Stat reports file metadata for an absolute path, under Root like ReadFile.
func (s RealSource) Stat(p string) (os.FileInfo, error) { return os.Stat(s.path(p)) }

// Stat reports file metadata under Dir.
func (f FixtureSource) Stat(p string) (os.FileInfo, error) {
	return os.Stat(filepath.Join(f.Dir, p))
}

// statOf stats path through src; ok is false when src cannot stat at all.
func statOf(src Source, path string) (fi os.FileInfo, ok bool, err error) {
	st, can := src.(Statter)
	if !can {
		return nil, false, nil
	}
	fi, err = st.Stat(path)
	return fi, true, err
}

// TimeoutRunner is the optional side of a Source that runs one command under
// its own bound instead of the source's default (a gate that legitimately takes
// longer than the per-command timeout). A Source without it is used through Run.
type TimeoutRunner interface {
	RunWithTimeout(ctx context.Context, d time.Duration, name string, args ...string) ([]byte, error)
}

// RunWithTimeout is Run under d.
func (s RealSource) RunWithTimeout(ctx context.Context, d time.Duration, name string, args ...string) ([]byte, error) {
	s.Timeout = d
	return s.run(ctx, false, name, args...)
}

// runBounded uses src's TimeoutRunner when it has one, else Run.
func runBounded(ctx context.Context, src Source, d time.Duration, name string, args ...string) ([]byte, error) {
	if r, ok := src.(TimeoutRunner); ok {
		return r.RunWithTimeout(ctx, d, name, args...)
	}
	return src.Run(ctx, name, args...)
}

// SymlinkResolver is the optional side of a Source that resolves symlinks in an
// absolute path, under Root (or Dir) like ReadFile. A Source without it makes
// two paths comparable only by name.
type SymlinkResolver interface {
	EvalSymlinks(path string) (string, error)
}

func (s RealSource) EvalSymlinks(p string) (string, error) {
	r, err := filepath.EvalSymlinks(s.path(p))
	if err != nil || s.Root == "" || s.Root == "/" {
		return r, err
	}
	root, rerr := filepath.EvalSymlinks(s.Root)
	if rerr != nil {
		return "", rerr
	}
	return underRoot(root, r)
}

func (f FixtureSource) EvalSymlinks(p string) (string, error) {
	root, err := filepath.EvalSymlinks(f.Dir)
	if err != nil {
		return "", err
	}
	r, err := filepath.EvalSymlinks(filepath.Join(f.Dir, p))
	if err != nil {
		return "", err
	}
	return underRoot(root, r)
}

func underRoot(root, p string) (string, error) {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("path resolves outside the source root")
	}
	return "/" + rel, nil
}

// resolvedPath is p with symlinks resolved through src when it can; else p.
func resolvedPath(src Source, p string) string {
	if r, ok := src.(SymlinkResolver); ok {
		if out, err := r.EvalSymlinks(p); err == nil {
			return out
		}
	}
	return p
}
