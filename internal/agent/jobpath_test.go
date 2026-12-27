package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestJobPath: existing toolchain dirs come first in ToolchainDirs order,
// missing ones are skipped, the inherited PATH follows, duplicates keep their
// first position (a gate job found `go` missing on node-4).
func TestJobPath(t *testing.T) {
	home := "/srv/user"
	present := map[string]bool{
		"/srv/user/.local/bin":              true,
		"/srv/user/.local/share/mise/shims": true,
		"/srv/user/go/bin":                  true,
	}
	got := JobPath(home, "/srv/user/.local/bin:/usr/local/bin:/usr/bin:/bin", func(d string) bool { return present[d] })
	want := "/srv/user/.local/bin:/srv/user/.local/share/mise/shims:/srv/user/go/bin:/usr/local/bin:/usr/bin:/bin"
	if got != want {
		t.Fatalf("JobPath:\n got %s\nwant %s", got, want)
	}
	if got := JobPath("", "/usr/bin", func(string) bool { return true }); got != "/usr/bin" {
		t.Fatalf("empty home must leave PATH alone, got %s", got)
	}
	if got := JobPath(home, "", func(string) bool { return false }); got != "" {
		t.Fatalf("nothing present and nothing inherited: got %q", got)
	}
}

// TestHostJobPathRealDirs runs the real stat path against a temp HOME.
func TestHostJobPathRealDirs(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local/share/mise/shims"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A file, not a directory, is not a toolchain dir.
	if err := os.MkdirAll(filepath.Join(home, ".cargo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".cargo/bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/usr/bin")
	got := HostJobPath()
	want := filepath.Join(home, ".local/share/mise/shims") + ":/usr/bin"
	if got != want {
		t.Fatalf("HostJobPath: got %s want %s", got, want)
	}
}

// TestLaunchArgvPath: the child's env carries PATH=<spec.Path> when the
// request names no PATH, the request's own PATH otherwise, and nothing when
// Path is empty; Path never goes on the wire.
func TestLaunchArgvPath(t *testing.T) {
	for _, kind := range []string{KindJob, KindAgent} {
		s := goodSpec()
		s.Kind = kind
		s.Path = "/h/.local/share/mise/shims:/usr/bin"
		argv := launchArgv(s)
		envAt := slices.Index(argv, "env")
		if envAt < 0 || !slices.Contains(argv[envAt:], "PATH=/h/.local/share/mise/shims:/usr/bin") {
			t.Fatalf("%s: host PATH missing from the child env: %q", kind, argv)
		}

		s.Env = map[string]string{"PATH": "/caller/bin"}
		argv = launchArgv(s)
		n := 0
		for _, a := range argv {
			if strings.HasPrefix(a, "PATH=") {
				n++
				if a != "PATH=/caller/bin" {
					t.Fatalf("%s: caller PATH overridden: %q", kind, argv)
				}
			}
		}
		if n != 1 {
			t.Fatalf("%s: want exactly the caller's PATH, got %d PATH entries: %q", kind, n, argv)
		}

		s = goodSpec()
		s.Kind = kind
		for _, a := range launchArgv(s) {
			if strings.HasPrefix(a, "PATH=") {
				t.Fatalf("%s: empty Path must add nothing: %q", kind, a)
			}
		}
	}
	s := goodSpec()
	s.Path = "/x"
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"/x"`) {
		t.Fatalf("Path leaked onto the wire: %s", b)
	}
}
