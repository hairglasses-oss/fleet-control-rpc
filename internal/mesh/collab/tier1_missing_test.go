package collab

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestMissingTier1BinaryReportsTier1Failed(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	checks := map[string]func(context.Context, string, []string) (bool, string, error){
		"CheckTier1Paths":           CheckTier1Paths,
		"DefaultTier1ConflictCheck": DefaultTier1ConflictCheck,
	}
	for name, check := range checks {
		clear, detail, err := check(context.Background(), "project", []string{"a"})
		if clear || detail != "tier1_failed" || err == nil {
			t.Fatalf("%s with no hg-tier1 on PATH: clear=%v detail=%q err=%v, want not-ok, tier1_failed and an error", name, clear, detail, err)
		}
	}
}

func TestTier1FailureWithoutOutputReportsTier1Failed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hg-tier1"), []byte("#!/bin/sh\nexit 3\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	clear, detail, err := CheckTier1Paths(context.Background(), "project", []string{"a"})
	if clear || detail != "tier1_failed" || err == nil {
		t.Fatalf("exit 3 with no output: clear=%v detail=%q err=%v, want not-ok and tier1_failed", clear, detail, err)
	}
}

func TestTier1ConflictWithNonzeroExitStillReportsConflict(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' '{\"paths\":[\"a\"],\"conflicts\":[{\"holder\":\"peer\"}]}'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "hg-tier1"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	clear, detail, _ := CheckTier1Paths(context.Background(), "project", []string{"a"})
	if clear || detail != "CONFLICT" {
		t.Fatalf("conflict with exit 1: clear=%v detail=%q, want not-ok and CONFLICT", clear, detail)
	}
}
