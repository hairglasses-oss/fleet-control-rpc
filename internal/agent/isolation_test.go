package agent

import (
	"strings"
	"testing"
)

func TestBuildIsolationPlanTier1Firecracker(t *testing.T) {
	spec := LaunchSpec{
		Schema:          SchemaLaunch,
		Kind:            KindJob,
		PlacementID:     "job-fc01",
		Cmd:             []string{"pytest", "-q"},
		Cwd:             "/data/work",
		MemoryMaxBytes:  8 << 30,
		MemoryHighBytes: 6 << 30,
		TasksMax:        2048,
		StateDir:        "/tmp/fc-state",
	}
	plan, err := BuildIsolationPlan(spec, ProfileTier1KVMFirecracker, true, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.Schema != IsolationSchema || plan.ResolvedProfile != ProfileTier1KVMFirecracker {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if plan.Firecracker == nil || plan.Firecracker.MemSizeMiB != 8192 || plan.Firecracker.VCPUCount != JobDefaultVCPUCount {
		t.Fatalf("unexpected firecracker config: %+v", plan.Firecracker)
	}
	if len(plan.WrappedCmd) == 0 || plan.WrappedCmd[0] != "firecracker-ctl" {
		t.Fatalf("expected firecracker-ctl wrapper, got %v", plan.WrappedCmd)
	}
	foundKVMAllow := false
	for _, p := range plan.PreExecProperties {
		if p == "DeviceAllow=/dev/kvm rw" {
			foundKVMAllow = true
		}
	}
	if !foundKVMAllow {
		t.Fatalf("missing DeviceAllow=/dev/kvm rw in pre_exec_properties: %v", plan.PreExecProperties)
	}
}

func TestBuildIsolationPlanRefusesFirecrackerWithoutKVM(t *testing.T) {
	spec := LaunchSpec{
		Schema:      SchemaLaunch,
		Kind:        KindAgent,
		PlacementID: "ag-nokvm1",
		Cmd:         []string{"claude"},
	}
	if _, err := BuildIsolationPlan(spec, ProfileTier1KVMFirecracker, false, true); err == nil || !strings.Contains(err.Error(), "/dev/kvm") {
		t.Fatalf("expected /dev/kvm refusal error, got %v", err)
	}
}

func TestBuildIsolationPlanAutoFallbacksToTier2Bwrap(t *testing.T) {
	spec := LaunchSpec{
		Schema:      SchemaLaunch,
		Kind:        KindAgent,
		PlacementID: "ag-bwrap1",
		Cmd:         []string{"claude"},
		Cwd:         "/var/lib/fleet/work",
	}
	updated, plan, err := ApplyIsolationToSpec(spec, ProfileAuto, false, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.ResolvedProfile != ProfileTier2CgroupV2Container {
		t.Fatalf("resolved profile = %q, want %q", plan.ResolvedProfile, ProfileTier2CgroupV2Container)
	}
	if plan.Firecracker != nil {
		t.Fatalf("tier2 plan must not carry firecracker config: %+v", plan.Firecracker)
	}
	if len(updated.Cmd) == 0 || updated.Cmd[0] != "bwrap" {
		t.Fatalf("expected bwrap command wrapper, got %v", updated.Cmd)
	}
	if updated.MemoryMaxBytes != DefaultMemoryMax || updated.MemoryHighBytes != DefaultMemoryHigh || updated.TasksMax != DefaultTasksMax {
		t.Fatalf("unexpected pre-exec resource defaults applied: %+v", updated)
	}
}

func TestValidateIsolationProfileAndLimitsNegativeControls(t *testing.T) {
	if err := ValidateIsolationProfile("tier99-bogus"); err == nil {
		t.Fatal("expected error for unsupported isolation profile")
	}
	badSpec := LaunchSpec{
		Schema:          SchemaLaunch,
		Kind:            KindJob,
		PlacementID:     "job-bad01",
		Cmd:             []string{"true"},
		MemoryMaxBytes:  4 << 30,
		MemoryHighBytes: 8 << 30,
	}
	if _, err := ComputeResourceLimits(badSpec); err == nil {
		t.Fatal("expected error when memory_high_bytes > memory_max_bytes")
	}
}
