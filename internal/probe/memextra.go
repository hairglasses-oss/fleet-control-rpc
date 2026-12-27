package probe

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Memory and throttle facts beyond the class labels. Facts only; no
// label, seat or error changes.
//
//	mem.swap_free_bytes      SwapFree from /proc/meminfo (with SwapTotal)
//	mem.swap_used_bytes      SwapTotal - SwapFree
//	mem.available_min_bytes  lowest MemAvailable this process saw over the last
//	                         MemAvailWindow (the agent is long-lived, so this
//	                         spans its recent probes; a one-shot probe sees one)
//	mem.available_window_s   seconds the minimum covers (0 for a single sample)
//	cpu.throttle_count       sum of core_throttle_count over every CPU that
//	                         exposes /sys/devices/system/cpu/cpu*/thermal_throttle
//	                         (Intel); absent where no CPU exposes it (AMD), never
//	                         a made-up zero
//	cpu.throttle_cpus        how many CPUs contributed to that sum

// MemAvailWindow is how far back mem.available_min_bytes looks.
const MemAvailWindow = 10 * time.Minute

type memAvailSample struct {
	at    time.Time
	bytes int64
}

var (
	memAvailMu      sync.Mutex
	memAvailSamples []memAvailSample
)

func collectMemExtra(ctx context.Context, src Source, now time.Time, facts map[string]string) {
	_ = ctx
	if raw, err := src.ReadFile("/proc/meminfo"); err == nil {
		body := string(raw)
		total, tok, terr := parseMeminfoKB(body, "SwapTotal")
		free, fok, ferr := parseMeminfoKB(body, "SwapFree")
		if tok && fok && terr == nil && ferr == nil && free <= total {
			facts["mem.swap_free_bytes"] = strconv.FormatInt(free, 10)
			facts["mem.swap_used_bytes"] = strconv.FormatInt(total-free, 10)
		}
		if avail, ok, err := parseMeminfoKB(body, "MemAvailable"); ok && err == nil {
			min, span := memAvailWindowed(now, avail)
			facts["mem.available_min_bytes"] = strconv.FormatInt(min, 10)
			facts["mem.available_window_s"] = strconv.FormatInt(int64(span/time.Second), 10)
		}
	}
	files, err := src.Glob("/sys/devices/system/cpu/cpu[0-9]*/thermal_throttle/core_throttle_count")
	if err != nil {
		return
	}
	var sum int64
	n := 0
	for _, f := range files {
		b, err := src.ReadFile(f)
		if err != nil {
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if err != nil || v < 0 {
			continue
		}
		sum += v
		n++
	}
	if n > 0 {
		facts["cpu.throttle_count"] = strconv.FormatInt(sum, 10)
		facts["cpu.throttle_cpus"] = strconv.Itoa(n)
	}
}

// memAvailWindowed records one reading and returns the minimum over the
// window and the time span it covers. A reading older than the newest kept one
// (clock step back) restarts the window.
func memAvailWindowed(now time.Time, avail int64) (int64, time.Duration) {
	memAvailMu.Lock()
	defer memAvailMu.Unlock()
	if n := len(memAvailSamples); n > 0 && now.Before(memAvailSamples[n-1].at) {
		memAvailSamples = nil
	}
	memAvailSamples = append(memAvailSamples, memAvailSample{at: now, bytes: avail})
	keep := memAvailSamples[:0]
	for _, s := range memAvailSamples {
		if now.Sub(s.at) <= MemAvailWindow {
			keep = append(keep, s)
		}
	}
	memAvailSamples = keep
	min := avail
	for _, s := range keep {
		if s.bytes < min {
			min = s.bytes
		}
	}
	return min, now.Sub(keep[0].at)
}
