package accounting

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDurableJobExitReceipt(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 11, 8, 7, 0, 0, 0, time.UTC)
	url := "https://artifacts.example/gate.log"
	r := ExitReceipt{Schema: ExitSchema, PlacementID: "job-1234", Unit: "job-job-1234.scope", StartedAt: start, EndedAt: start.Add(time.Minute), ExitCode: 7, ArtifactURL: &url}
	for range 2 {
		if err := WriteReceipt(dir, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadReceipts(dir)
	if err != nil || len(got) != 1 || got[0].ExitCode != 7 || *got[0].ArtifactURL != url || !got[0].EndedAt.Equal(r.EndedAt) {
		t.Fatalf("receipt %+v %v", got, err)
	}
	r.ExitCode = 0
	if WriteReceipt(dir, r) == nil {
		t.Fatal("conflicting receipt replaced original")
	}
	got, _ = ReadReceipts(dir)
	if got[0].ExitCode != 7 {
		t.Fatal("original overwritten")
	}
	if info, err := os.Stat(filepath.Join(dir, r.PlacementID+".json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("receipt permissions")
	}
	signed := "https://artifacts.example/gate?token=credential"
	r.ArtifactURL = &signed
	if r.Validate() == nil {
		t.Fatal("signed URL accepted")
	}
}
