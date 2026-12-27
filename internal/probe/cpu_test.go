package probe

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// cpuinfoBlocks builds /proc/cpuinfo with `cores` physical cores and
// `tpc` threads per core on one package.
func cpuinfoBlocks(cores, tpc int) string {
	var b strings.Builder
	n := 0
	for t := 0; t < tpc; t++ {
		for c := 0; c < cores; c++ {
			fmt.Fprintf(&b, "processor\t: %d\nmodel name\t: Test CPU @ 3GHz\nphysical id\t: 0\nsiblings\t: %d\ncore id\t\t: %d\ncpu cores\t: %d\n\n", n, cores*tpc, c, cores)
			n++
		}
	}
	return b.String()
}

func cpuFix(t *testing.T, cpuinfo string, extra map[string]string) Source {
	t.Helper()
	dir := t.TempDir()
	if cpuinfo != "" {
		mustWrite(t, filepath.Join(dir, "proc/cpuinfo"), cpuinfo)
	}
	for p, body := range extra {
		mustWrite(t, filepath.Join(dir, p), body)
	}
	return FixtureSource{Dir: dir}
}

func acMains() map[string]string {
	return map[string]string{
		"sys/class/power_supply/AC/type":   "Mains\n",
		"sys/class/power_supply/AC/online": "1\n",
	}
}

func TestCollectCPUNode1Fixture(t *testing.T) {
	facts := map[string]string{}
	l := collectCPU(context.Background(), FixtureSource{Dir: "testdata/host-node-1-like"}, facts)
	if l.State != StateObserved || l.Value != "perf" || l.Axis != AxisCPU {
		t.Fatalf("got %+v", l)
	}
	if l.Evidence["cores_physical"] != "16" || l.Evidence["threads"] != "32" {
		t.Errorf("evidence %v", l.Evidence)
	}
	if l.Evidence["power_source"] != "no-battery" {
		t.Errorf("power_source %q", l.Evidence["power_source"])
	}
	if l.Evidence["scaling_cur_freq_khz"] != "4461516" || l.Evidence["cpuinfo_max_freq_khz"] != "4501000" {
		t.Errorf("freq evidence %v", l.Evidence)
	}
	if !strings.Contains(l.Reason, "not verified by this probe") {
		t.Errorf("reason %q", l.Reason)
	}
	for k, want := range map[string]string{
		"cpu.model":          "AMD Ryzen 9 7950X 16-Core Processor",
		"cpu.cores_physical": "16",
		"cpu.threads":        "32",
		"cpu.power_source":   "no-battery",
	} {
		if facts[k] != want {
			t.Errorf("facts[%s]=%q want %q", k, facts[k], want)
		}
	}
}

func TestCollectCPUClasses(t *testing.T) {
	battery := map[string]string{
		"sys/class/power_supply/BAT0/type":   "Battery\n",
		"sys/class/power_supply/BAT0/status": "Discharging\n",
		"sys/class/power_supply/AC/type":     "Mains\n",
		"sys/class/power_supply/AC/online":   "0\n",
	}
	batAC := map[string]string{
		"sys/class/power_supply/BAT0/type":   "Battery\n",
		"sys/class/power_supply/BAT0/status": "Charging\n",
		"sys/class/power_supply/AC/type":     "Mains\n",
		"sys/class/power_supply/AC/online":   "1\n",
	}
	cases := []struct {
		name    string
		cores   int
		tpc     int
		extra   map[string]string
		want    string
		wantPow string
	}{
		{"1 core", 1, 1, nil, "low", "no-battery"},
		{"4 cores boundary", 4, 2, nil, "low", "no-battery"},
		{"5 cores", 5, 1, nil, "std", "no-battery"},
		{"6 cores", 6, 2, acMains(), "std", "mains"},
		{"8 cores boundary", 8, 2, nil, "perf", "no-battery"},
		{"9 cores boundary", 9, 1, nil, "perf", "no-battery"},
		{"16 cores mains", 16, 2, acMains(), "perf", "mains"},
		{"16 cores on battery", 16, 2, battery, "low", "battery"},
		{"16 cores battery but AC online", 16, 2, batAC, "perf", "mains"},
		{"6 cores on battery", 6, 1, battery, "low", "battery"},
		{"threads not cores: 4 cores 8 threads", 4, 2, nil, "low", "no-battery"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			facts := map[string]string{}
			l := collectCPU(context.Background(), cpuFix(t, cpuinfoBlocks(c.cores, c.tpc), c.extra), facts)
			if l.State != StateObserved || l.Value != c.want {
				t.Fatalf("got %+v want %s", l, c.want)
			}
			if l.Evidence["power_source"] != c.wantPow {
				t.Errorf("power_source %q want %q", l.Evidence["power_source"], c.wantPow)
			}
			if l.Evidence["cores_physical"] != fmt.Sprint(c.cores) || facts["cpu.cores_physical"] != fmt.Sprint(c.cores) {
				t.Errorf("cores evidence %v facts %v", l.Evidence, facts)
			}
			if l.Evidence["threads"] != fmt.Sprint(c.cores*c.tpc) {
				t.Errorf("threads %q", l.Evidence["threads"])
			}
			if !strings.Contains(l.Reason, "static") {
				t.Errorf("reason lacks static note: %q", l.Reason)
			}
		})
	}
}

func TestCollectCPUPerfReasonExact(t *testing.T) {
	l := collectCPU(context.Background(), cpuFix(t, cpuinfoBlocks(10, 1), nil), map[string]string{})
	want := "static: cores>=8 on AC; sustained all-core and thermal throttle not verified by this probe"
	if l.Reason != want {
		t.Errorf("reason %q", l.Reason)
	}
}

func TestCollectCPUBatteryNoMains(t *testing.T) {
	cases := []struct {
		name, status, want string
		state              string
	}{
		{"discharging", "Discharging", "low", StateObserved},
		{"charging", "Charging", "perf", StateObserved},
		{"full", "Full", "perf", StateObserved},
		{"not charging", "Not charging", "perf", StateObserved},
		{"unknown status", "Unknown", "", StateUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := cpuFix(t, cpuinfoBlocks(12, 1), map[string]string{
				"sys/class/power_supply/BAT0/type":   "Battery\n",
				"sys/class/power_supply/BAT0/status": c.status + "\n",
			})
			l := collectCPU(context.Background(), src, map[string]string{})
			if l.State != c.state || l.Value != c.want {
				t.Fatalf("got %+v", l)
			}
		})
	}
}

func TestCollectCPUUnknownPaths(t *testing.T) {
	cases := []struct {
		name string
		src  Source
		want string
	}{
		{"empty tree", FixtureSource{Dir: t.TempDir()}, "/proc/cpuinfo"},
		{"cpuinfo without processors", cpuFix(t, "garbage line\nno colon here\n", nil), "no processor entries"},
		{"no core ids and no sysfs", cpuFix(t, "processor\t: 0\nmodel name\t: ARM\n\nprocessor\t: 1\nmodel name\t: ARM\n", nil), "physical core count unavailable"},
		{"mains online malformed", cpuFix(t, cpuinfoBlocks(12, 1), map[string]string{
			"sys/class/power_supply/AC/type":   "Mains\n",
			"sys/class/power_supply/AC/online": "maybe\n",
		}), "not 0 or 1"},
		{"mains online missing", cpuFix(t, cpuinfoBlocks(12, 1), map[string]string{
			"sys/class/power_supply/AC/type": "Mains\n",
		}), "online"},
		{"supply type unreadable", cpuFix(t, cpuinfoBlocks(12, 1), map[string]string{
			"sys/class/power_supply/AC/online": "1\n",
		}), "/type"},
		{"battery with no mains and no status", cpuFix(t, cpuinfoBlocks(12, 1), map[string]string{
			"sys/class/power_supply/BAT0/type": "Battery\n",
		}), "battery present"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			facts := map[string]string{}
			l := collectCPU(context.Background(), c.src, facts)
			if l.State != StateUnknown || l.Value != "" {
				t.Fatalf("got %+v", l)
			}
			if !strings.Contains(l.Reason, c.want) {
				t.Errorf("reason %q lacks %q", l.Reason, c.want)
			}
		})
	}
}

func TestCollectCPUSysfsFallback(t *testing.T) {
	// No physical id/core id (ARM style): cores come from distinct
	// thread_siblings_list values, never from the thread count.
	var cpuinfo strings.Builder
	extra := map[string]string{}
	for i := 0; i < 16; i++ {
		fmt.Fprintf(&cpuinfo, "processor\t: %d\nmodel name\t: ARM Test\n\n", i)
		// 8 cores, 2 threads each: cpuN pairs with cpu(N^1).
		lo := i &^ 1
		extra[fmt.Sprintf("sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", i)] = fmt.Sprintf("%d-%d\n", lo, lo+1)
	}
	l := collectCPU(context.Background(), cpuFix(t, cpuinfo.String(), extra), map[string]string{})
	if l.State != StateObserved || l.Value != "perf" {
		t.Fatalf("got %+v", l)
	}
	if l.Evidence["cores_physical"] != "8" || l.Evidence["threads"] != "16" {
		t.Errorf("evidence %v", l.Evidence)
	}
	if !strings.Contains(l.Evidence["cores_source"], "thread_siblings_list") {
		t.Errorf("cores_source %q", l.Evidence["cores_source"])
	}
}

func TestCollectCPUSysfsFallbackEmptyFile(t *testing.T) {
	src := cpuFix(t, "processor\t: 0\n\n", map[string]string{
		"sys/devices/system/cpu/cpu0/topology/thread_siblings_list": "\n",
	})
	l := collectCPU(context.Background(), src, map[string]string{})
	if l.State != StateUnknown || !strings.Contains(l.Reason, "is empty") {
		t.Fatalf("got %+v", l)
	}
}

func TestCollectCPUPartialPairsFallsBack(t *testing.T) {
	// One processor lacks core id: the pair set would undercount, so it is
	// not trusted and the sysfs fallback (absent here) decides => unknown.
	body := "processor\t: 0\nphysical id\t: 0\ncore id\t: 0\n\nprocessor\t: 1\nphysical id\t: 0\n\n"
	l := collectCPU(context.Background(), cpuFix(t, body, nil), map[string]string{})
	if l.State != StateUnknown {
		t.Fatalf("got %+v", l)
	}
}

func TestCollectCPUMultiSocketDistinctPairs(t *testing.T) {
	// Same core ids on two packages are different cores.
	var b strings.Builder
	n := 0
	for p := 0; p < 2; p++ {
		for c := 0; c < 3; c++ {
			fmt.Fprintf(&b, "processor\t: %d\nphysical id\t: %d\ncore id\t: %d\n\n", n, p, c)
			n++
		}
	}
	l := collectCPU(context.Background(), cpuFix(t, b.String(), nil), map[string]string{})
	if l.State != StateObserved || l.Evidence["cores_physical"] != "6" || l.Value != "std" {
		t.Fatalf("got %+v", l)
	}
}

func TestCollectCPUFreqHintIsEvidenceOnly(t *testing.T) {
	cases := []struct {
		name  string
		extra map[string]string
		has   bool
	}{
		{"throttled", map[string]string{
			"sys/devices/system/cpu/cpu0/cpufreq/scaling_cur_freq": "800000\n",
			"sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq": "4500000\n",
		}, true},
		{"missing max", map[string]string{
			"sys/devices/system/cpu/cpu0/cpufreq/scaling_cur_freq": "800000\n",
		}, false},
		{"malformed", map[string]string{
			"sys/devices/system/cpu/cpu0/cpufreq/scaling_cur_freq": "abc\n",
			"sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq": "4500000\n",
		}, false},
		{"zero max", map[string]string{
			"sys/devices/system/cpu/cpu0/cpufreq/scaling_cur_freq": "1\n",
			"sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq": "0\n",
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := collectCPU(context.Background(), cpuFix(t, cpuinfoBlocks(16, 2), c.extra), map[string]string{})
			if l.State != StateObserved || l.Value != "perf" {
				t.Fatalf("freq hint changed the decision: %+v", l)
			}
			if _, ok := l.Evidence["scaling_cur_freq_khz"]; ok != c.has {
				t.Errorf("evidence presence %v want %v: %v", ok, c.has, l.Evidence)
			}
		})
	}
}
