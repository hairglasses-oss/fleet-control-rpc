package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

const (
	IsolationSchema               = "fleet.isolation.v1"
	ProfileTier1KVMFirecracker    = probe.ComputeUnitTierKVMFirecracker
	ProfileTier2CgroupV2Container = probe.ComputeUnitTierCgroupV2Container
	ProfileAuto                   = "auto"

	DefaultVCPUCount       = 2
	JobDefaultVCPUCount    = 4
	DefaultNoFileLimit     = uint64(65536)
	DefaultAgentOOMScore   = -200
	DefaultJobOOMScore     = 200
	DefaultJobNice         = 5
	DefaultFirecrackerSock = "/run/user"
	DefaultKernelPath      = "/var/lib/firecracker/vmlinux.bin"
	DefaultRootfsPath      = "/var/lib/firecracker/rootfs.ext4"
)

type ResourceLimits struct {
	VCPUCount       int    `json:"vcpu_count"`
	MemoryMaxBytes  int64  `json:"memory_max_bytes"`
	MemoryHighBytes int64  `json:"memory_high_bytes"`
	TasksMax        int    `json:"tasks_max"`
	NoFileLimit     uint64 `json:"nofile_limit"`
	RuntimeMaxSec   int    `json:"runtime_max_sec"`
	CPUWeight       int    `json:"cpu_weight"`
	IOWeight        int    `json:"io_weight"`
	Nice            int    `json:"nice"`
	OOMScoreAdj     int    `json:"oom_score_adj"`
}

type FirecrackerVMConfig struct {
	VMID            string `json:"vm_id"`
	SocketPath      string `json:"socket_path"`
	KernelImagePath string `json:"kernel_image_path"`
	RootfsPath      string `json:"rootfs_path"`
	VCPUCount       int    `json:"vcpu_count"`
	MemSizeMiB      int64  `json:"mem_size_mib"`
	Smt             bool   `json:"smt"`
	TrackDirtyPages bool   `json:"track_dirty_pages"`
	BootArgs        string `json:"boot_args"`
}

type IsolationPlan struct {
	Schema            string               `json:"schema"`
	PlacementID       string               `json:"placement_id"`
	Kind              string               `json:"kind"`
	RequestedProfile  string               `json:"requested_profile"`
	ResolvedProfile   string               `json:"resolved_profile"`
	KVMAvailable      bool                 `json:"kvm_available"`
	CgroupIODelegated bool                 `json:"cgroup_io_delegated"`
	Limits            ResourceLimits       `json:"limits"`
	PreExecProperties []string             `json:"pre_exec_properties"`
	WrappedCmd        []string             `json:"wrapped_cmd"`
	Firecracker       *FirecrackerVMConfig `json:"firecracker,omitempty"`
}

func ValidateIsolationProfile(profile string) error {
	switch strings.TrimSpace(profile) {
	case "", ProfileAuto, ProfileTier1KVMFirecracker, ProfileTier2CgroupV2Container:
		return nil
	default:
		return fmt.Errorf("unsupported isolation profile %q (want %s, %s, or %s)", profile, ProfileTier1KVMFirecracker, ProfileTier2CgroupV2Container, ProfileAuto)
	}
}

func ComputeResourceLimits(s LaunchSpec) (ResourceLimits, error) {
	if s.MemoryMaxBytes < 0 {
		return ResourceLimits{}, errors.New("memory_max_bytes must not be negative")
	}
	if s.MemoryHighBytes < 0 {
		return ResourceLimits{}, errors.New("memory_high_bytes must not be negative")
	}
	if s.TasksMax < 0 {
		return ResourceLimits{}, errors.New("tasks_max must not be negative")
	}
	memMax := s.MemoryMaxBytes
	if memMax == 0 {
		memMax = DefaultMemoryMax
	}
	memHigh := s.MemoryHighBytes
	if memHigh == 0 {
		if memMax < DefaultMemoryHigh {
			memHigh = (memMax * 4) / 5
		} else {
			memHigh = DefaultMemoryHigh
		}
	}
	if memHigh > memMax {
		return ResourceLimits{}, errors.New("memory_high_bytes must not exceed memory_max_bytes")
	}
	tasks := s.TasksMax
	if tasks == 0 {
		tasks = DefaultTasksMax
	}
	vcpus := DefaultVCPUCount
	cpuWeight := 100
	ioWeight := 100
	nice := 0
	oomScore := DefaultAgentOOMScore
	if s.Kind == KindJob {
		vcpus = JobDefaultVCPUCount
		cpuWeight = JobCPUWeight
		ioWeight = JobIOWeight
		nice = DefaultJobNice
		oomScore = DefaultJobOOMScore
	}
	runtimeSec := int(s.scopeRuntimeMax().Seconds())
	if runtimeSec < MinRuntimeMaxS {
		return ResourceLimits{}, fmt.Errorf("runtime_max_s must be at least %d", MinRuntimeMaxS)
	}
	return ResourceLimits{
		VCPUCount:       vcpus,
		MemoryMaxBytes:  memMax,
		MemoryHighBytes: memHigh,
		TasksMax:        tasks,
		NoFileLimit:     DefaultNoFileLimit,
		RuntimeMaxSec:   runtimeSec,
		CPUWeight:       cpuWeight,
		IOWeight:        ioWeight,
		Nice:            nice,
		OOMScoreAdj:     oomScore,
	}, nil
}

func PreExecSystemdProperties(limits ResourceLimits, profile string) []string {
	cpuQuotaPct := limits.VCPUCount * 100
	props := []string{
		"MemoryMax=" + strconv.FormatInt(limits.MemoryMaxBytes, 10),
		"MemoryHigh=" + strconv.FormatInt(limits.MemoryHighBytes, 10),
		"TasksMax=" + strconv.Itoa(limits.TasksMax),
		"CPUQuota=" + strconv.Itoa(cpuQuotaPct) + "%",
		"CPUWeight=" + strconv.Itoa(limits.CPUWeight),
		"IOWeight=" + strconv.Itoa(limits.IOWeight),
		"IOAccounting=yes",
		"CPUAccounting=yes",
		"MemoryAccounting=yes",
		"TasksAccounting=yes",
		"LimitNOFILE=" + strconv.FormatUint(limits.NoFileLimit, 10),
		"OOMScoreAdjust=" + strconv.Itoa(limits.OOMScoreAdj),
		"NoNewPrivileges=yes",
		"PrivateTmp=yes",
		"ProtectControlGroups=yes",
		"ProtectKernelModules=yes",
	}
	if profile == ProfileTier1KVMFirecracker {
		props = append(props, "DeviceAllow=/dev/kvm rw", "DevicePolicy=closed")
	} else {
		props = append(props, "DevicePolicy=closed")
	}
	return props
}

func buildFirecrackerWrapper(s LaunchSpec, limits ResourceLimits) ([]string, *FirecrackerVMConfig) {
	memMiB := limits.MemoryMaxBytes >> 20
	if memMiB < 256 {
		memMiB = 256
	}
	stateBase := s.StateDir
	if stateBase == "" {
		stateBase = filepath.Join(DefaultFirecrackerSock, strconv.Itoa(os.Getuid()), "fleet-firecracker")
	}
	sockPath := filepath.Join(stateBase, "fc-"+s.Kind+"-"+s.PlacementID+".sock")
	fcCfg := &FirecrackerVMConfig{
		VMID:            s.Kind + "-" + s.PlacementID,
		SocketPath:      sockPath,
		KernelImagePath: DefaultKernelPath,
		RootfsPath:      DefaultRootfsPath,
		VCPUCount:       limits.VCPUCount,
		MemSizeMiB:      memMiB,
		Smt:             false,
		TrackDirtyPages: true,
		BootArgs:        "console=ttyS0 reboot=k panic=1 pci=off",
	}
	argv := []string{
		"firecracker-ctl",
		"run",
		"--id", fcCfg.VMID,
		"--api-sock", fcCfg.SocketPath,
		"--kernel", fcCfg.KernelImagePath,
		"--rootfs", fcCfg.RootfsPath,
		"--vcpu-count", strconv.Itoa(fcCfg.VCPUCount),
		"--mem-size-mib", strconv.FormatInt(fcCfg.MemSizeMiB, 10),
		"--",
	}
	argv = append(argv, s.Cmd...)
	return argv, fcCfg
}

func buildBwrapWrapper(s LaunchSpec) []string {
	argv := []string{
		"bwrap",
		"--unshare-ipc",
		"--unshare-pid",
		"--unshare-uts",
		"--die-with-parent",
		"--ro-bind", "/usr", "/usr",
		"--ro-bind", "/bin", "/bin",
		"--ro-bind", "/lib", "/lib",
		"--ro-bind", "/etc", "/etc",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
	}
	if s.Cwd != "" {
		argv = append(argv, "--bind", s.Cwd, s.Cwd, "--chdir", s.Cwd)
	}
	argv = append(argv, "--")
	argv = append(argv, s.Cmd...)
	return argv
}

func BuildIsolationPlan(s LaunchSpec, requestedProfile string, kvmAvailable, cgroupIODelegated bool) (IsolationPlan, error) {
	if reason := Validate(s); reason != "" {
		return IsolationPlan{}, errors.New(reason)
	}
	if err := ValidateIsolationProfile(requestedProfile); err != nil {
		return IsolationPlan{}, err
	}
	limits, err := ComputeResourceLimits(s)
	if err != nil {
		return IsolationPlan{}, err
	}
	reqProf := strings.TrimSpace(requestedProfile)
	if reqProf == "" {
		reqProf = ProfileAuto
	}
	var resolved string
	switch reqProf {
	case ProfileTier1KVMFirecracker:
		if !kvmAvailable {
			return IsolationPlan{}, errors.New("tier1-kvm-firecracker requires /dev/kvm availability on host")
		}
		resolved = ProfileTier1KVMFirecracker
	case ProfileTier2CgroupV2Container:
		resolved = ProfileTier2CgroupV2Container
	default:
		if kvmAvailable {
			resolved = ProfileTier1KVMFirecracker
		} else {
			resolved = ProfileTier2CgroupV2Container
		}
	}

	props := PreExecSystemdProperties(limits, resolved)
	var wrapped []string
	var fcCfg *FirecrackerVMConfig
	if resolved == ProfileTier1KVMFirecracker {
		wrapped, fcCfg = buildFirecrackerWrapper(s, limits)
	} else {
		wrapped = buildBwrapWrapper(s)
	}

	return IsolationPlan{
		Schema:            IsolationSchema,
		PlacementID:       s.PlacementID,
		Kind:              s.Kind,
		RequestedProfile:  reqProf,
		ResolvedProfile:   resolved,
		KVMAvailable:      kvmAvailable,
		CgroupIODelegated: cgroupIODelegated,
		Limits:            limits,
		PreExecProperties: props,
		WrappedCmd:        wrapped,
		Firecracker:       fcCfg,
	}, nil
}

func ApplyIsolationToSpec(s LaunchSpec, requestedProfile string, kvmAvailable, cgroupIODelegated bool) (LaunchSpec, IsolationPlan, error) {
	plan, err := BuildIsolationPlan(s, requestedProfile, kvmAvailable, cgroupIODelegated)
	if err != nil {
		return s, IsolationPlan{}, err
	}
	out := s
	out.MemoryMaxBytes = plan.Limits.MemoryMaxBytes
	out.MemoryHighBytes = plan.Limits.MemoryHighBytes
	out.TasksMax = plan.Limits.TasksMax
	out.Cmd = append([]string(nil), plan.WrappedCmd...)
	return out, plan, nil
}

func DetectHostIsolationCapabilities(ctx context.Context, src probe.Source, uid int) (kvmAvailable, cgroupIODelegated bool) {
	rep := probe.Collect(ctx, src, probe.Options{UID: &uid, Iperf3Interval: 0})
	return rep.Facts[probe.FactKVMAvailable] == "true", rep.Facts[probe.FactCgroupIODelegated] == "true"
}
