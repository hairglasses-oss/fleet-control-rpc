package probe

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// memReserveBytes is the fixed OS+desktop reserve subtracted from MemTotal.
// The standard defines the class on MemAvailable at idle, which a live probe
// cannot observe, so the class is decided from MemTotal minus this reserve.
const memReserveBytes int64 = 8 << 30

// memNominalStep rounds MemTotal up to the installed module size: the kernel
// reports 31.2 GiB on a 32 GB laptop (firmware and kernel reservations), and
// the standard names "32 GB laptops" as the typical mem.m host, so the class
// is decided on installed RAM, not on what the kernel left visible.
// MemTotal is always a little below the installed module size.
const memNominalStep int64 = 4 << 30

func nominalRAM(total int64) int64 {
	if total <= 0 {
		return 0
	}
	return (total + memNominalStep - 1) / memNominalStep * memNominalStep
}

const (
	memXLFloor int64 = 96 << 30
	memLFloor  int64 = 48 << 30
	memMFloor  int64 = 24 << 30
)

// parseMeminfoKB returns the byte value of key from /proc/meminfo text. The
// bool is false when the key is absent; the error is set when the line is
// present but malformed.
func parseMeminfoKB(body, key string) (int64, bool, error) {
	for _, line := range strings.Split(body, "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != key {
			continue
		}
		f := strings.Fields(rest)
		if len(f) != 2 || f[1] != "kB" {
			return 0, true, fmt.Errorf("%s line malformed: %q", key, strings.TrimSpace(line))
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil || n < 0 {
			return 0, true, fmt.Errorf("%s value not a non-negative integer: %q", key, f[0])
		}
		if n > math.MaxInt64/1024 {
			return 0, true, fmt.Errorf("%s value overflows: %q", key, f[0])
		}
		return n * 1024, true, nil
	}
	return 0, false, nil
}

// collectMem classifies memory from /proc/meminfo: MemTotal minus a fixed
// 8 GiB reserve against the xl/l/m floors of the standard.
func collectMem(ctx context.Context, src Source, facts map[string]string) Label {
	_ = ctx
	raw, err := src.ReadFile("/proc/meminfo")
	if err != nil {
		return unknown(AxisMem, "cannot read /proc/meminfo: "+err.Error())
	}
	body := string(raw)

	total, found, err := parseMeminfoKB(body, "MemTotal")
	if err != nil {
		return unknown(AxisMem, "malformed /proc/meminfo: "+err.Error())
	}
	if !found || total == 0 {
		return unknown(AxisMem, "MemTotal missing or zero in /proc/meminfo")
	}
	avail, found, err := parseMeminfoKB(body, "MemAvailable")
	if err != nil {
		return unknown(AxisMem, "malformed /proc/meminfo: "+err.Error())
	}
	if !found {
		return unknown(AxisMem, "MemAvailable missing in /proc/meminfo")
	}
	swap, swapFound, err := parseMeminfoKB(body, "SwapTotal")
	if err != nil {
		return unknown(AxisMem, "malformed /proc/meminfo: "+err.Error())
	}

	facts["mem.total_bytes"] = strconv.FormatInt(total, 10)
	facts["mem.available_bytes"] = strconv.FormatInt(avail, 10)
	ev := map[string]string{
		"/proc/meminfo MemTotal":     strconv.FormatInt(total, 10),
		"/proc/meminfo MemAvailable": strconv.FormatInt(avail, 10),
		"reserve_bytes":              strconv.FormatInt(memReserveBytes, 10),
	}
	if swapFound {
		facts["mem.swap_total_bytes"] = strconv.FormatInt(swap, 10)
		ev["/proc/meminfo SwapTotal"] = strconv.FormatInt(swap, 10)
	}

	nominal := nominalRAM(total)
	eff := nominal - memReserveBytes
	ev["nominal_bytes"] = strconv.FormatInt(nominal, 10)
	ev["effective_bytes"] = strconv.FormatInt(eff, 10)
	basis := "installed RAM (MemTotal rounded up to 4 GiB) minus fixed 8 GiB OS+desktop reserve (MemAvailable at idle cannot be observed live)"
	switch {
	case eff >= memXLFloor:
		return observed(AxisMem, "xl", basis+": effective >= 96 GiB", ev)
	case eff >= memLFloor:
		return observed(AxisMem, "l", basis+": effective >= 48 GiB", ev)
	case eff >= memMFloor:
		return observed(AxisMem, "m", basis+": effective >= 24 GiB", ev)
	}
	l := unknown(AxisMem, "below mem.m floor (24 GiB): host is not a fleet agent host")
	l.Evidence = ev
	return l
}
