package probe

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func procTree(t *testing.T, comms ...string) FixtureSource {
	t.Helper()
	dir := t.TempDir()
	for i, c := range comms {
		mustWrite(t, filepath.Join(dir, "proc", strconv.Itoa(100+i), "comm"), c+"\n")
	}
	return FixtureSource{Dir: dir}
}

func TestCollectCompositor(t *testing.T) {
	self := os.Getuid()
	cases := []struct {
		name  string
		comms []string
		want  string
	}{
		{"niri", []string{"bash", "niri", "foot"}, CompositorNiri},
		{"hyprland", []string{"Hyprland"}, CompositorHyprland},
		{"kwin wayland", []string{"kwin_wayland"}, CompositorKwin},
		{"kwin x11", []string{"kwin_x11"}, CompositorKwin},
		{"gnome", []string{"gnome-shell"}, CompositorGnome},
		{"none", []string{"bash", "sshd", "tmux: server"}, CompositorNone},
		{"priority niri over gnome", []string{"gnome-shell", "niri"}, CompositorNiri},
		{"no processes", nil, CompositorUnknown},
		{"similar name is not a match", []string{"niri-session", "kwin"}, CompositorNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := collectCompositor(procTree(t, c.comms...), self); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

// TestCollectCompositorOwnUIDOnly: a process owned by another uid must not
// count even when it is the only compositor.
func TestCollectCompositorOwnUIDOnly(t *testing.T) {
	src := procTree(t, "niri", "bash")
	// Pretend the probe runs as someone else: the fixture's owner is ignored.
	if got := collectCompositor(src, os.Getuid()+1); got != CompositorUnknown {
		t.Fatalf("foreign uid scan: got %q", got)
	}
	if got := collectCompositor(src, os.Getuid()); got != CompositorNiri {
		t.Fatalf("own uid scan: got %q", got)
	}
}

type noStatSource struct{ Source }

func TestCollectCompositorNoStatter(t *testing.T) {
	src := noStatSource{procTree(t, "niri")}
	if got := collectCompositor(src, os.Getuid()); got != CompositorUnknown {
		t.Fatalf("got %q", got)
	}
}

func TestHostMapPath(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"HG_HOST_SORT_STATE": "/x/map.json", "XDG_STATE_HOME": "/s", "HOME": "/h"}, "/x/map.json"},
		{map[string]string{"XDG_STATE_HOME": "/s", "HOME": "/h"}, "/s/niri/host-map.json"},
		{map[string]string{"HOME": "/h"}, "/h/.local/state/niri/host-map.json"},
		{map[string]string{}, ""},
	}
	for _, c := range cases {
		if got := hostMapPath(env(c.env)); got != c.want {
			t.Errorf("%v: got %q want %q", c.env, got, c.want)
		}
	}
}

func TestCollectHostMap(t *testing.T) {
	home := "/home/probe"
	mt := time.Date(2026, 11, 10, 8, 30, 15, 0, time.UTC)
	homeEnv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	t.Run("present, body never read", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, home, ".local/state/niri/host-map.json")
		// A directory named like the file cannot be read as a file: if the
		// collector tried to open it for contents, this case would error out.
		// A stat-only collector reports its mtime.
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		f := map[string]string{}
		collectHostMap(FixtureSource{Dir: dir}, Options{Getenv: homeEnv}, f)
		if f[FactHostMapMtime] != "2026-11-10T08:30:15Z" || len(f) != 1 {
			t.Fatalf("facts %v", f)
		}
	})
	t.Run("present file", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, home, ".local/state/niri/host-map.json")
		mustWrite(t, p, "{}")
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		f := map[string]string{}
		collectHostMap(FixtureSource{Dir: dir}, Options{Getenv: homeEnv}, f)
		if f[FactHostMapMtime] != "2026-11-10T08:30:15Z" {
			t.Fatalf("facts %v", f)
		}
	})
	t.Run("absent", func(t *testing.T) {
		f := map[string]string{}
		collectHostMap(FixtureSource{Dir: t.TempDir()}, Options{Getenv: homeEnv}, f)
		if f[FactHostMapMtime] != HostMapAbsent {
			t.Fatalf("facts %v", f)
		}
	})
	t.Run("override", func(t *testing.T) {
		dir := t.TempDir()
		mustWrite(t, filepath.Join(dir, "alt.json"), "x")
		if err := os.Chtimes(filepath.Join(dir, "alt.json"), mt, mt); err != nil {
			t.Fatal(err)
		}
		o := Options{Getenv: func(k string) string {
			if k == "HG_HOST_SORT_STATE" {
				return "/alt.json"
			}
			return ""
		}}
		f := map[string]string{}
		collectHostMap(FixtureSource{Dir: dir}, o, f)
		if f[FactHostMapMtime] != "2026-11-10T08:30:15Z" {
			t.Fatalf("facts %v", f)
		}
	})
	t.Run("no env publishes nothing", func(t *testing.T) {
		f := map[string]string{}
		collectHostMap(FixtureSource{Dir: t.TempDir()}, Options{Getenv: func(string) string { return "" }}, f)
		if len(f) != 0 {
			t.Fatalf("facts %v", f)
		}
	})
	t.Run("no statter publishes nothing", func(t *testing.T) {
		f := map[string]string{}
		collectHostMap(noStatSource{FixtureSource{Dir: t.TempDir()}}, Options{Getenv: homeEnv}, f)
		if len(f) != 0 {
			t.Fatalf("facts %v", f)
		}
	})
}

// TestCollectPublishesDesktopAndSlotFacts: the new facts ride on Report.Facts
// and never change labels, seats or Errors.
func TestCollectPublishesDesktopAndSlotFacts(t *testing.T) {
	src := procTree(t, "niri")
	o := Options{
		Hostname: "node-1", Now: func() time.Time { return time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC) },
		Getenv: func(k string) string {
			if k == "HOME" {
				return "/home/TestCollectPublishes"
			}
			return ""
		},
	}
	base := Collect(context.Background(), src, Options{Hostname: "node-1", Now: o.Now})
	r := Collect(context.Background(), src, o)
	for k, want := range map[string]string{FactCompositor: "niri", FactHostMapMtime: "absent", FactClaudeSource: "unknown", FactClaudeForced: "false"} {
		if r.Facts[k] != want {
			t.Errorf("fact %s = %q, want %q", k, r.Facts[k], want)
		}
	}
	if len(r.Errors) != len(base.Errors) {
		t.Fatalf("new facts changed Errors: %v vs %v", r.Errors, base.Errors)
	}
}
