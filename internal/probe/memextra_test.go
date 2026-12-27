package probe

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func resetMemAvail() {
	memAvailMu.Lock()
	memAvailSamples = nil
	memAvailMu.Unlock()
}

func mxMeminfo(avail, swapTotal, swapFree string) string {
	return "MemTotal:       65536000 kB\nMemAvailable:   " + avail + " kB\nSwapTotal:      " + swapTotal + " kB\nSwapFree:       " + swapFree + " kB\n"
}

func TestCollectMemExtra(t *testing.T) {
	resetMemAvail()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "proc", "meminfo"), mxMeminfo("4000", "1000", "250"), 0o644)
	writeFile(t, filepath.Join(dir, "sys/devices/system/cpu/cpu0/thermal_throttle/core_throttle_count"), "5\n", 0o644)
	writeFile(t, filepath.Join(dir, "sys/devices/system/cpu/cpu1/thermal_throttle/core_throttle_count"), "7\n", 0o644)
	writeFile(t, filepath.Join(dir, "sys/devices/system/cpu/cpu2/thermal_throttle/core_throttle_count"), "junk\n", 0o644)
	src := FixtureSource{Dir: dir}
	t0 := time.Date(2026, 11, 13, 17, 0, 0, 0, time.UTC)
	facts := map[string]string{}
	collectMemExtra(context.Background(), src, t0, facts)
	want := map[string]string{
		"mem.swap_free_bytes": "256000", "mem.swap_used_bytes": "768000",
		"mem.available_min_bytes": "4096000", "mem.available_window_s": "0",
		"cpu.throttle_count": "12", "cpu.throttle_cpus": "2",
	}
	if len(facts) != len(want) {
		t.Errorf("facts = %v", facts)
	}
	for k, v := range want {
		if facts[k] != v {
			t.Errorf("%s = %q, want %q", k, facts[k], v)
		}
	}
	// A dip two minutes later is the minimum; it ages out after the window.
	writeFile(t, filepath.Join(dir, "proc", "meminfo"), mxMeminfo("1000", "1000", "250"), 0o644)
	facts = map[string]string{}
	collectMemExtra(context.Background(), src, t0.Add(2*time.Minute), facts)
	if facts["mem.available_min_bytes"] != "1024000" || facts["mem.available_window_s"] != "120" {
		t.Fatalf("dip: %v", facts)
	}
	writeFile(t, filepath.Join(dir, "proc", "meminfo"), mxMeminfo("3000", "1000", "250"), 0o644)
	facts = map[string]string{}
	collectMemExtra(context.Background(), src, t0.Add(3*time.Minute), facts)
	if facts["mem.available_min_bytes"] != "1024000" || facts["mem.available_window_s"] != "180" {
		t.Fatalf("a recovery inside the window must keep the dip: %v", facts)
	}
	facts = map[string]string{}
	collectMemExtra(context.Background(), src, t0.Add(2*time.Minute+MemAvailWindow+time.Second), facts)
	if facts["mem.available_min_bytes"] != "3072000" {
		t.Fatalf("dip did not age out: %v", facts)
	}
	// A clock step back restarts the window.
	facts = map[string]string{}
	collectMemExtra(context.Background(), src, t0, facts)
	if facts["mem.available_window_s"] != "0" {
		t.Fatalf("clock step: %v", facts)
	}
}

func TestCollectMemExtraAbsent(t *testing.T) {
	resetMemAvail()
	dir := t.TempDir()
	// no swap lines, free > total is refused, no throttle files (AMD)
	writeFile(t, filepath.Join(dir, "proc", "meminfo"), "MemAvailable: 10 kB\nSwapTotal: 5 kB\nSwapFree: 9 kB\n", 0o644)
	facts := map[string]string{}
	collectMemExtra(context.Background(), FixtureSource{Dir: dir}, time.Now(), facts)
	for _, k := range []string{"mem.swap_free_bytes", "mem.swap_used_bytes", "cpu.throttle_count", "cpu.throttle_cpus"} {
		if v, ok := facts[k]; ok {
			t.Errorf("%s published as %q", k, v)
		}
	}
	if facts["mem.available_min_bytes"] != "10240" {
		t.Errorf("min = %q", facts["mem.available_min_bytes"])
	}
	facts = map[string]string{}
	collectMemExtra(context.Background(), FixtureSource{Dir: t.TempDir()}, time.Now(), facts)
	if len(facts) != 0 {
		t.Errorf("no meminfo, no sysfs: %v", facts)
	}
}
