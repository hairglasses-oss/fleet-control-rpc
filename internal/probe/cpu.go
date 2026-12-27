package probe

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Core thresholds: 4 cores or fewer is low, 5 to 7 is std, 8 or more on AC is
// perf (the standard says 8+ perf cores).
const (
	cpuLowMaxCores = 4
	cpuStdMaxCores = 8
)

const cpuStaticNote = "static: sustained all-core clock and thermal throttle (10-minute stress-ng) not verified by this probe"

// collectCPU labels the cpu axis from static evidence only: physical core
// count and power source. A 60 s read-only probe cannot run stress-ng, so the
// Reason says the sustained-clock half of the standard row is not verified.
func collectCPU(ctx context.Context, src Source, facts map[string]string) Label {
	_ = ctx
	raw, err := src.ReadFile("/proc/cpuinfo")
	if err != nil {
		return unknown(AxisCPU, "cannot read /proc/cpuinfo: "+err.Error())
	}
	ci := parseCPUInfo(string(raw))
	if ci.threads == 0 {
		return unknown(AxisCPU, "/proc/cpuinfo has no processor entries")
	}
	ev := map[string]string{"threads": strconv.Itoa(ci.threads)}
	if ci.model != "" {
		ev["model"] = ci.model
		facts["cpu.model"] = ci.model
	}
	facts["cpu.threads"] = strconv.Itoa(ci.threads)

	cores, coresSrc := ci.cores, "/proc/cpuinfo:(physical id,core id)"
	if cores == 0 {
		var ferr string
		cores, ferr = coresFromSiblings(src)
		coresSrc = "/sys/devices/system/cpu/cpu*/topology/thread_siblings_list"
		if cores == 0 {
			return unknown(AxisCPU, "physical core count unavailable: /proc/cpuinfo lacks physical id/core id pairs and "+ferr)
		}
	}
	ev["cores_physical"] = strconv.Itoa(cores)
	ev["cores_source"] = coresSrc
	facts["cpu.cores_physical"] = strconv.Itoa(cores)

	if cur, max, ok := cpuFreqHint(src); ok {
		ev["scaling_cur_freq_khz"] = strconv.FormatInt(cur, 10)
		ev["cpuinfo_max_freq_khz"] = strconv.FormatInt(max, 10)
		ev["freq_ratio_note"] = fmt.Sprintf("%.2f of max at probe time (evidence only, does not decide)", float64(cur)/float64(max))
	}

	power, perr := cpuPowerSource(src, ev)
	if perr != "" {
		return unknown(AxisCPU, perr)
	}
	ev["power_source"] = power
	facts["cpu.power_source"] = power

	switch {
	case power == "battery":
		return observed(AxisCPU, "low", "static: on battery; "+cpuStaticNote, ev)
	case cores <= cpuLowMaxCores:
		return observed(AxisCPU, "low", fmt.Sprintf("static: %d physical cores <= %d; %s", cores, cpuLowMaxCores, cpuStaticNote), ev)
	case cores < cpuStdMaxCores:
		return observed(AxisCPU, "std", fmt.Sprintf("static: %d physical cores (5 to 7); %s", cores, cpuStaticNote), ev)
	default:
		return observed(AxisCPU, "perf", "static: cores>=8 on AC; sustained all-core and thermal throttle not verified by this probe", ev)
	}
}

type cpuInfo struct {
	threads int
	cores   int // distinct (physical id, core id); 0 when not derivable
	model   string
}

func parseCPUInfo(s string) cpuInfo {
	var ci cpuInfo
	pairs := map[string]bool{}
	for _, block := range strings.Split(s, "\n\n") {
		var isProc bool
		var phys, core string
		var hasPhys, hasCore bool
		for _, line := range strings.Split(block, "\n") {
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			switch k {
			case "processor":
				isProc = true
			case "physical id":
				phys, hasPhys = v, true
			case "core id":
				core, hasCore = v, true
			case "model name":
				if ci.model == "" {
					ci.model = v
				}
			}
		}
		if !isProc {
			continue
		}
		ci.threads++
		if hasPhys && hasCore {
			pairs[phys+"/"+core] = true
		}
	}
	// Only trust the pairs when every processor reported them; a partial
	// listing would undercount.
	if len(pairs) > 0 && countProcWithPairs(s) == ci.threads {
		ci.cores = len(pairs)
	}
	return ci
}

func countProcWithPairs(s string) int {
	n := 0
	for _, block := range strings.Split(s, "\n\n") {
		var p, c, proc bool
		for _, line := range strings.Split(block, "\n") {
			k, _, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			switch strings.TrimSpace(k) {
			case "processor":
				proc = true
			case "physical id":
				p = true
			case "core id":
				c = true
			}
		}
		if proc && p && c {
			n++
		}
	}
	return n
}

// coresFromSiblings counts distinct thread_siblings_list values, one per
// physical core. The second return value explains a zero count.
func coresFromSiblings(src Source) (int, string) {
	files, err := src.Glob("/sys/devices/system/cpu/cpu[0-9]*/topology/thread_siblings_list")
	if err != nil {
		return 0, "thread_siblings_list glob failed: " + err.Error()
	}
	if len(files) == 0 {
		return 0, "no thread_siblings_list files found"
	}
	sort.Strings(files)
	seen := map[string]bool{}
	for _, f := range files {
		b, err := src.ReadFile(f)
		if err != nil {
			return 0, "cannot read " + f + ": " + err.Error()
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return 0, f + " is empty"
		}
		seen[v] = true
	}
	return len(seen), ""
}

func cpuFreqHint(src Source) (cur, max int64, ok bool) {
	cb, err1 := src.ReadFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_cur_freq")
	mb, err2 := src.ReadFile("/sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq")
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	c, e1 := strconv.ParseInt(strings.TrimSpace(string(cb)), 10, 64)
	m, e2 := strconv.ParseInt(strings.TrimSpace(string(mb)), 10, 64)
	if e1 != nil || e2 != nil || m <= 0 || c < 0 {
		return 0, 0, false
	}
	return c, m, true
}

// cpuPowerSource returns "mains" (a Mains supply reads online=1), "battery"
// (a battery is present and no Mains is online) or "no-battery" (no Battery
// supply at all: a desktop is on AC). A non-empty second value is the reason
// the source could not be decided.
func cpuPowerSource(src Source, ev map[string]string) (string, string) {
	supplies, err := src.Glob("/sys/class/power_supply/*")
	if err != nil {
		return "", "cannot list /sys/class/power_supply: " + err.Error()
	}
	sort.Strings(supplies)
	var mainsOnline, mainsSeen, batteries int
	var batStatus []string
	for _, p := range supplies {
		tb, err := src.ReadFile(p + "/type")
		if err != nil {
			return "", "cannot read " + p + "/type: " + err.Error()
		}
		switch strings.TrimSpace(string(tb)) {
		case "Mains":
			mainsSeen++
			ob, err := src.ReadFile(p + "/online")
			if err != nil {
				return "", "cannot read " + p + "/online: " + err.Error()
			}
			switch strings.TrimSpace(string(ob)) {
			case "1":
				mainsOnline++
			case "0":
			default:
				return "", p + "/online is not 0 or 1: " + strings.TrimSpace(string(ob))
			}
		case "Battery":
			batteries++
			if sb, err := src.ReadFile(p + "/status"); err == nil {
				batStatus = append(batStatus, strings.TrimSpace(string(sb)))
			}
		}
	}
	ev["power_mains_supplies"] = strconv.Itoa(mainsSeen)
	ev["power_mains_online"] = strconv.Itoa(mainsOnline)
	ev["power_batteries"] = strconv.Itoa(batteries)
	if mainsOnline > 0 {
		return "mains", ""
	}
	if batteries == 0 {
		return "no-battery", ""
	}
	if mainsSeen > 0 {
		return "battery", ""
	}
	// Battery present but no Mains supply to read: fall back to battery status.
	ev["power_battery_status"] = strings.Join(batStatus, ",")
	for _, s := range batStatus {
		if s == "Discharging" {
			return "battery", ""
		}
	}
	for _, s := range batStatus {
		if s == "Charging" || s == "Full" || s == "Not charging" {
			return "mains", ""
		}
	}
	return "", "battery present but no Mains supply and battery status unreadable or unrecognised"
}
