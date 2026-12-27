package probe

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// minCUDAVRAMGiB is the standard's gpu.cuda floor: NVIDIA with 10 GB+ VRAM.
const minCUDAVRAMGiB = 10

const nvidiaPCIVendor = 0x10de

type gpuRow struct {
	name, driver string
	mib          int64
}

// collectGPU labels the gpu axis: cuda:<vram_gb> or none.
//
// Evidence is the nvidia-smi CSV (name, memory.total MiB, driver). When the
// command fails, the PCI bus decides whether the absence is real (no NVIDIA
// display device at all) or a failure (device present, tool unavailable).
func collectGPU(ctx context.Context, src Source, facts map[string]string) Label {
	out, err := src.Run(ctx, "nvidia-smi",
		"--query-gpu=name,memory.total,driver_version", "--format=csv,noheader,nounits")
	if err != nil {
		return gpuFromPCI(src, err)
	}
	rows, perr := parseGPURows(string(out))
	if perr != nil {
		return unknown(AxisGPU, "nvidia-smi output unparsable: "+perr.Error())
	}
	best := rows[0]
	for _, r := range rows[1:] {
		if r.mib > best.mib {
			best = r
		}
	}
	ev := map[string]string{
		"nvidia-smi.name":   best.name,
		"nvidia-smi.driver": best.driver,
		"nvidia-smi.mib":    strconv.FormatInt(best.mib, 10),
		"nvidia-smi.gpus":   strconv.Itoa(len(rows)),
	}
	if facts != nil {
		facts["gpu.name"] = best.name
		facts["gpu.vram_mib"] = strconv.FormatInt(best.mib, 10)
		facts["gpu.driver"] = best.driver
	}
	gib := best.mib / 1024
	if gib >= minCUDAVRAMGiB {
		return observed(AxisGPU, fmt.Sprintf("cuda:%d", gib),
			fmt.Sprintf("NVIDIA GPU with %d GiB VRAM (floor %d GiB)", gib, minCUDAVRAMGiB), ev)
	}
	return observed(AxisGPU, "none", "discrete GPU under 10 GiB", ev)
}

func parseGPURows(s string) ([]gpuRow, error) {
	var rows []gpuRow
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 3 {
			return nil, fmt.Errorf("row %q has fewer than 3 fields", line)
		}
		// Name may itself contain commas; memory and driver are the last two.
		driver := strings.TrimSpace(parts[len(parts)-1])
		memS := strings.TrimSpace(parts[len(parts)-2])
		name := strings.TrimSpace(strings.Join(parts[:len(parts)-2], ","))
		mib, err := strconv.ParseInt(memS, 10, 64)
		if err != nil || mib <= 0 {
			return nil, fmt.Errorf("row %q memory.total %q is not a positive MiB integer", line, memS)
		}
		if name == "" || driver == "" {
			return nil, fmt.Errorf("row %q has an empty name or driver", line)
		}
		rows = append(rows, gpuRow{name: name, driver: driver, mib: mib})
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no GPU rows")
	}
	return rows, nil
}

// gpuFromPCI decides what a failed nvidia-smi means by looking at the PCI bus.
func gpuFromPCI(src Source, runErr error) Label {
	vendors, err := src.Glob("/sys/bus/pci/devices/*/vendor")
	if err != nil || len(vendors) == 0 {
		return unknown(AxisGPU, "nvidia-smi failed and PCI device list unavailable")
	}
	ev := map[string]string{"nvidia-smi.error": runErr.Error(), "pci.devices": strconv.Itoa(len(vendors))}
	unreadable := 0
	for _, vp := range vendors {
		vb, err := src.ReadFile(vp)
		if err != nil {
			unreadable++
			continue
		}
		v, err := parseHex(string(vb))
		if err != nil {
			unreadable++
			continue
		}
		if v != nvidiaPCIVendor {
			continue
		}
		dir := strings.TrimSuffix(vp, "vendor")
		cb, err := src.ReadFile(dir + "class")
		if err != nil {
			unreadable++
			continue
		}
		c, err := parseHex(string(cb))
		if err != nil {
			unreadable++
			continue
		}
		if c>>16 == 0x03 { // display controller
			ev["pci.nvidia_device"] = strings.TrimSuffix(strings.TrimPrefix(dir, "/sys/bus/pci/devices/"), "/")
			l := unknown(AxisGPU, "nvidia device present, nvidia-smi unavailable")
			l.Evidence = ev
			return l
		}
	}
	if unreadable > 0 {
		ev["pci.unreadable"] = strconv.Itoa(unreadable)
		l := unknown(AxisGPU, "nvidia-smi failed and some PCI devices unreadable")
		l.Evidence = ev
		return l
	}
	return observed(AxisGPU, "none", "no NVIDIA PCI device", ev)
}

func parseHex(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	return strconv.ParseUint(s, 16, 32)
}
