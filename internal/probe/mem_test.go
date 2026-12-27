package probe

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func memBody(totalBytes int64) string {
	return fmt.Sprintf("MemTotal:       %d kB\nMemFree:        1000 kB\nMemAvailable:   %d kB\nSwapTotal:      2048 kB\n",
		totalBytes/1024, totalBytes/2048)
}

func TestCollectMemNode1Fixture(t *testing.T) {
	facts := map[string]string{}
	l := collectMem(context.Background(), FixtureSource{Dir: filepath.Join("testdata", "host-node-1-like")}, facts)
	if l.State != StateObserved || l.Value != "xl" || l.Axis != AxisMem {
		t.Fatalf("got %+v", l)
	}
	if facts["mem.total_bytes"] != "137438953472" || facts["mem.available_bytes"] != "68719476736" || facts["mem.swap_total_bytes"] != "68719476736" {
		t.Fatalf("facts %v", facts)
	}
	if l.Evidence["/proc/meminfo MemAvailable"] != "68719476736" || !strings.Contains(l.Reason, "8 GiB") {
		t.Fatalf("evidence/reason %+v", l)
	}
}

func TestCollectMemClasses(t *testing.T) {
	cases := []struct {
		name  string
		total int64
		want  string // "" => unknown
	}{
		{"xl exactly 104GiB", 104 * gib, "xl"},
		{"just below xl (rounds up to 104)", 104*gib - 1024, "xl"},
		{"100GiB stays l", 100 * gib, "l"},
		{"l exactly 56GiB", 56 * gib, "l"},
		{"just below l (rounds up to 56)", 56*gib - 1024, "l"},
		{"52GiB stays m", 52 * gib, "m"},
		{"m exactly 32GiB", 32 * gib, "m"},
		{"just below m (rounds up to 32)", 32*gib - 1024, "m"},
		{"node-3 live MemTotal 31.18GiB is m", 33476464640, "m"}, // measured 2026-11-07 on node-3
		{"28GiB is below m", 28 * gib, ""},
		{"16GiB", 16 * gib, ""},
		{"tiny below reserve", 4 * gib, ""},
		{"128GiB", 128 * gib, "xl"},
		{"64GiB", 64 * gib, "l"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "proc/meminfo"), memBody(c.total))
			facts := map[string]string{}
			l := collectMem(context.Background(), FixtureSource{Dir: dir}, facts)
			if c.want == "" {
				if l.State != StateUnknown || l.Value != "" || l.Reason != "below mem.m floor (24 GiB): host is not a fleet agent host" {
					t.Fatalf("want unknown floor, got %+v", l)
				}
			} else if l.State != StateObserved || l.Value != c.want {
				t.Fatalf("want %s got %+v", c.want, l)
			}
			if facts["mem.total_bytes"] != fmt.Sprint(c.total/1024*1024) {
				t.Fatalf("facts %v", facts)
			}
		})
	}
}

func TestCollectMemUnknownPaths(t *testing.T) {
	cases := []struct {
		name, body string
		write      bool
		reason     string
	}{
		{"missing file", "", false, "cannot read"},
		{"empty file", "", true, "MemTotal missing"},
		{"no MemTotal", "MemAvailable: 100 kB\n", true, "MemTotal missing"},
		{"zero MemTotal", "MemTotal: 0 kB\nMemAvailable: 0 kB\n", true, "MemTotal missing"},
		{"no MemAvailable", "MemTotal: 134217728 kB\n", true, "MemAvailable missing"},
		{"non-numeric", "MemTotal: lots kB\nMemAvailable: 1 kB\n", true, "malformed"},
		{"negative", "MemTotal: -5 kB\nMemAvailable: 1 kB\n", true, "malformed"},
		{"wrong unit", "MemTotal: 134217728 MB\nMemAvailable: 1 kB\n", true, "malformed"},
		{"no unit", "MemTotal: 134217728\nMemAvailable: 1 kB\n", true, "malformed"},
		{"bad available", "MemTotal: 134217728 kB\nMemAvailable: x kB\n", true, "malformed"},
		{"bad swap", "MemTotal: 134217728 kB\nMemAvailable: 1 kB\nSwapTotal: x kB\n", true, "malformed"},
		{"overflow", "MemTotal: 99999999999999999 kB\nMemAvailable: 1 kB\n", true, "malformed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.write {
				mustWrite(t, filepath.Join(dir, "proc/meminfo"), c.body)
			}
			l := collectMem(context.Background(), FixtureSource{Dir: dir}, map[string]string{})
			if l.State != StateUnknown || l.Value != "" || !strings.Contains(l.Reason, c.reason) {
				t.Fatalf("got %+v", l)
			}
		})
	}
}

func TestCollectMemEmptyTree(t *testing.T) {
	l := collectMem(context.Background(), FixtureSource{Dir: t.TempDir()}, map[string]string{})
	if l.State != StateUnknown {
		t.Fatalf("got %+v", l)
	}
}

func TestCollectMemNoSwapLine(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "proc/meminfo"), "MemTotal: 134217728 kB\nMemAvailable: 1000 kB\n")
	facts := map[string]string{}
	l := collectMem(context.Background(), FixtureSource{Dir: dir}, facts)
	if l.State != StateObserved || l.Value != "xl" {
		t.Fatalf("got %+v", l)
	}
	if _, ok := facts["mem.swap_total_bytes"]; ok {
		t.Fatalf("swap fact must be absent: %v", facts)
	}
}
