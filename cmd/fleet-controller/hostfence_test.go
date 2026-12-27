package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/hostfence"
)

func TestStartRefusedOnUnusableExclusionConfig(t *testing.T) {
	t.Setenv("FCP_MULTIHOST", "1")
	t.Setenv(hostfence.EnvPrefixes, "")
	t.Setenv(hostfence.EnvPrefixesFile, filepath.Join(t.TempDir(), "absent"))
	hostfence.Reload()
	t.Cleanup(hostfence.Reload)
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	errf, err := os.Create(filepath.Join(dir, "err"))
	if err != nil {
		t.Fatal(err)
	}
	defer errf.Close()
	if rc := runCtx(context.Background(), nil, out, errf); rc != 1 {
		t.Fatalf("rc = %d, want 1 (refuse to start)", rc)
	}
	b, _ := os.ReadFile(errf.Name())
	if !strings.Contains(string(b), "refusing to start") {
		t.Fatalf("stderr = %q", b)
	}
}
