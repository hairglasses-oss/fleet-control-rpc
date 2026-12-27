package probe

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	ComputeUnitSchema                = "fleet.compute-unit.v1"
	FactComputeUnitSchema            = "compute_unit.schema"
	FactKVMAvailable                 = "kvm_available"
	FactCgroupIODelegated            = "cgroup_io_delegated"
	FactComputeUnitTier              = "compute_unit_tier"
	FactADOTCollectorActive          = "adot_collector_active"
	ComputeUnitTierKVMFirecracker    = "tier1-kvm-firecracker"
	ComputeUnitTierCgroupV2Container = "tier2-cgroup-v2-container"
	DefaultADOTUnit                  = "hg-adot-collector.service"
)

func probeKVMAvailable(src Source) (bool, bool) {
	fi, ok, err := statOf(src, "/dev/kvm")
	if !ok {
		return false, false
	}
	if err == nil {
		if fi.IsDir() {
			return false, true
		}
		if rs, isReal := src.(RealSource); isReal && (rs.Root == "" || rs.Root == "/") {
			f, oerr := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
			if oerr != nil {
				return false, true
			}
			_ = f.Close()
			return true, true
		}
		if fi.Mode().Perm()&0o222 == 0 {
			return false, true
		}
		return true, true
	}
	if errors.Is(err, fs.ErrPermission) {
		return false, true
	}
	if errors.Is(err, fs.ErrNotExist) {
		_, devOK, devErr := statOf(src, "/dev")
		if devOK && devErr == nil {
			return false, true
		}
		return false, false
	}
	return false, false
}

func probeCgroupIODelegated(src Source, uid int) (bool, bool) {
	uidStr := strconv.Itoa(uid)
	p := filepath.Join("/sys/fs/cgroup/user.slice", "user-"+uidStr+".slice", "user@"+uidStr+".service", "cgroup.subtree_control")
	b, err := src.ReadFile(p)
	if err == nil {
		for _, f := range strings.Fields(string(b)) {
			if f == "io" {
				return true, true
			}
		}
		return false, true
	}
	if errors.Is(err, fs.ErrNotExist) {
		_, cgOK, cgErr := statOf(src, "/sys/fs/cgroup")
		if cgOK && cgErr == nil {
			return false, true
		}
		return false, false
	}
	return false, false
}

func probeADOTCollectorActive(ctx context.Context, src Source, unit string) (bool, bool) {
	if unit == "" {
		unit = DefaultADOTUnit
	}
	ctx, cancel := context.WithTimeout(ctx, deployCmdTimeout)
	defer cancel()
	out, err := src.Run(ctx, "systemctl", "--no-pager", "--user", "show", "-p", "LoadState,ActiveState", unit)
	if err != nil {
		return false, false
	}
	props := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if props["LoadState"] == "not-found" {
		return false, true
	}
	switch props["ActiveState"] {
	case "active":
		return true, true
	case "inactive", "failed", "deactivating", "activating", "reloading":
		return false, true
	default:
		return false, false
	}
}

func collectComputeUnit(ctx context.Context, src Source, o Options, facts map[string]string) {
	published := false
	if kvm, ok := probeKVMAvailable(src); ok {
		facts[FactKVMAvailable] = strconv.FormatBool(kvm)
		if kvm {
			facts[FactComputeUnitTier] = ComputeUnitTierKVMFirecracker
		} else {
			facts[FactComputeUnitTier] = ComputeUnitTierCgroupV2Container
		}
		published = true
	}
	if cgio, ok := probeCgroupIODelegated(src, o.uid()); ok {
		facts[FactCgroupIODelegated] = strconv.FormatBool(cgio)
		published = true
	}
	if adot, ok := probeADOTCollectorActive(ctx, src, DefaultADOTUnit); ok {
		facts[FactADOTCollectorActive] = strconv.FormatBool(adot)
		published = true
	}
	if published {
		facts[FactComputeUnitSchema] = ComputeUnitSchema
	}
}
