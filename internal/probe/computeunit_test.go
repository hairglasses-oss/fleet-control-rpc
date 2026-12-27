package probe

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCollectComputeUnitTier1AndActiveADOT(t *testing.T) {
	dir := t.TempDir()
	uid := 1000
	if err := os.MkdirAll(filepath.Join(dir, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dev", "kvm"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	cgDir := filepath.Join(dir, "sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service")
	if err := os.MkdirAll(cgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "cgroup.subtree_control"), []byte("cpu io memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmd", "systemctl.__no_pager.out"), []byte("LoadState=loaded\nActiveState=active\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	facts := map[string]string{}
	collectComputeUnit(context.Background(), FixtureSource{Dir: dir}, Options{UID: &uid}, facts)

	want := map[string]string{
		FactComputeUnitSchema:   ComputeUnitSchema,
		FactKVMAvailable:        "true",
		FactCgroupIODelegated:   "true",
		FactComputeUnitTier:     ComputeUnitTierKVMFirecracker,
		FactADOTCollectorActive: "true",
	}
	for k, w := range want {
		if got := facts[k]; got != w {
			t.Errorf("%s = %q, want %q", k, got, w)
		}
	}
}

func TestCollectComputeUnitTier2FallbackAndInactiveADOT(t *testing.T) {
	dir := t.TempDir()
	uid := 1000
	if err := os.MkdirAll(filepath.Join(dir, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	cgDir := filepath.Join(dir, "sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service")
	if err := os.MkdirAll(cgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "cgroup.subtree_control"), []byte("cpu memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmd", "systemctl.__no_pager.out"), []byte("LoadState=not-found\nActiveState=inactive\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	facts := map[string]string{}
	collectComputeUnit(context.Background(), FixtureSource{Dir: dir}, Options{UID: &uid}, facts)

	want := map[string]string{
		FactComputeUnitSchema:   ComputeUnitSchema,
		FactKVMAvailable:        "false",
		FactCgroupIODelegated:   "false",
		FactComputeUnitTier:     ComputeUnitTierCgroupV2Container,
		FactADOTCollectorActive: "false",
	}
	for k, w := range want {
		if got := facts[k]; got != w {
			t.Errorf("%s = %q, want %q", k, got, w)
		}
	}
}

func TestCollectComputeUnitReadOnlyKVMAndUnknownADOT(t *testing.T) {
	dir := t.TempDir()
	uid := 1000
	if err := os.MkdirAll(filepath.Join(dir, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dev", "kvm"), nil, 0o444); err != nil {
		t.Fatal(err)
	}

	facts := map[string]string{}
	collectComputeUnit(context.Background(), FixtureSource{Dir: dir}, Options{UID: &uid}, facts)

	if got := facts[FactKVMAvailable]; got != "false" {
		t.Fatalf("kvm_available = %q, want false", got)
	}
	if got := facts[FactComputeUnitTier]; got != ComputeUnitTierCgroupV2Container {
		t.Fatalf("compute_unit_tier = %q, want %q", got, ComputeUnitTierCgroupV2Container)
	}
	if _, ok := facts[FactADOTCollectorActive]; ok {
		t.Fatalf("adot_collector_active unexpectedly present without systemctl fixture: %q", facts[FactADOTCollectorActive])
	}
	if _, ok := facts[FactCgroupIODelegated]; ok {
		t.Fatalf("cgroup_io_delegated unexpectedly present without /sys/fs/cgroup: %q", facts[FactCgroupIODelegated])
	}
}

func TestCollectComputeUnitUncapturedTreeOmitsAll(t *testing.T) {
	dir := t.TempDir()
	uid := 1000
	facts := map[string]string{}
	collectComputeUnit(context.Background(), FixtureSource{Dir: dir}, Options{UID: &uid}, facts)
	if len(facts) != 0 {
		t.Fatalf("expected empty facts on uncaptured tree, got %+v", facts)
	}
}
