package probe

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// collectSeats implements the standard's rule: a host publishes
// seats = floor(min(MemAvailable / 12 GB, nproc / 2)). seatBytes is the
// per-seat size; the 12 GiB default is the standard's stated value, not a
// measurement. Both inputs must be read for the result to be observed.
func collectSeats(ctx context.Context, src Source, seatBytes int64) Seats {
	_ = ctx
	s := Seats{SeatBytes: seatBytes, State: StateUnknown}
	if seatBytes <= 0 {
		s.Reason = fmt.Sprintf("invalid seat size %d bytes", seatBytes)
		return s
	}
	s.Rule = fmt.Sprintf("floor(min(MemAvailable/%d, nproc/2)); seat size is the standard default, not measured", seatBytes)

	mem, err := readMemAvailable(src)
	if err != nil {
		s.Reason = "MemAvailable: " + err.Error()
		return s
	}
	n, err := readNProc(src)
	if err != nil {
		s.Reason = "nproc: " + err.Error()
		return s
	}
	s.MemAvailableB = mem
	s.NProc = n

	// Slice usage can include page cache already accounted for in MemAvailable,
	// and processes without leases. It is not reclaimable admission capacity.
	byMem := mem / seatBytes
	byCPU := int64(n / 2)
	count := byMem
	if byCPU < count {
		count = byCPU
	}
	if count < 0 {
		count = 0
	}
	s.Count = int(count)
	s.State = StateObserved
	return s
}

func readMemAvailable(src Source) (int64, error) {
	b, err := src.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, fmt.Errorf("read /proc/meminfo: %v", err)
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		f := strings.Fields(strings.TrimPrefix(line, "MemAvailable:"))
		if len(f) != 2 || f[1] != "kB" {
			return 0, fmt.Errorf("malformed MemAvailable line %q", line)
		}
		kb, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil || kb < 0 || kb > math.MaxInt64/1024 {
			return 0, fmt.Errorf("malformed MemAvailable value %q", f[0])
		}
		return kb * 1024, nil
	}
	return 0, fmt.Errorf("no MemAvailable line in /proc/meminfo")
}

// readNProc counts online CPUs from /sys/devices/system/cpu/online, falling
// back to "processor" lines in /proc/cpuinfo when that file is unreadable or
// malformed.
func readNProc(src Source) (int, error) {
	var onlineErr error
	if b, err := src.ReadFile("/sys/devices/system/cpu/online"); err == nil {
		n, perr := parseCPURanges(strings.TrimSpace(string(b)))
		if perr == nil {
			return n, nil
		}
		onlineErr = fmt.Errorf("cpu/online: %v", perr)
	} else {
		onlineErr = fmt.Errorf("read cpu/online: %v", err)
	}
	b, err := src.ReadFile("/proc/cpuinfo")
	if err != nil {
		return 0, fmt.Errorf("%v; read /proc/cpuinfo: %v", onlineErr, err)
	}
	n := 0
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "processor") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, "processor"))
		if strings.HasPrefix(rest, ":") {
			n++
		}
	}
	if n == 0 {
		return 0, fmt.Errorf("%v; no processor lines in /proc/cpuinfo", onlineErr)
	}
	return n, nil
}

// parseCPURanges counts CPUs in a kernel list such as "0-31" or "0-3,8-11".
func parseCPURanges(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty cpu list")
	}
	total := 0
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return 0, fmt.Errorf("malformed cpu list %q", s)
		}
		z := a
		if isRange {
			z, err = strconv.Atoi(hi)
			if err != nil || z < a {
				return 0, fmt.Errorf("malformed cpu list %q", s)
			}
		}
		total += z - a + 1
	}
	return total, nil
}
