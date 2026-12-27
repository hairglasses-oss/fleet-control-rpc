package probe

import (
	"os"
	"path/filepath"
	"testing"
)

// mustWrite creates a fixture file, making parent directories.
func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gib is shared by the mem and seats tables.
const gib = int64(1) << 30
