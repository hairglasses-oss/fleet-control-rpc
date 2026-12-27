package evidence

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// "at" is always UTC, even when the clock returns a +05:00 time; the day file
// name follows the UTC date as well.
func TestAppendAtIsUTC(t *testing.T) {
	zone := time.FixedZone("UTC+5", 5*60*60)
	// 2026-11-08 02:04:05 +05:00 is 2026-11-07 21:04:05 UTC: the local and
	// UTC dates differ, so a non-UTC day file would be named 20261108.
	local := time.Date(2026, 11, 8, 2, 4, 5, 6, zone)
	dir := filepath.Join(t.TempDir(), "evidence")
	l := &Log{Dir: dir, Now: func() time.Time { return local }}
	if err := l.Append(fixture("p-0001")); err != nil {
		t.Fatal(err)
	}
	lines := readLines(t, filepath.Join(dir, "placement-20261107.log"))
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(lines))
	}
	var got struct {
		At string `json:"at"`
	}
	if err := json.Unmarshal(lines[0], &got); err != nil {
		t.Fatal(err)
	}
	if want := "2026-11-07T21:04:05.000000006Z"; got.At != want {
		t.Fatalf("at = %q, want %q", got.At, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "placement-20261108.log")); err == nil {
		t.Error("day file was named by the local date, not the UTC date")
	}
}

// A newly created evidence file has mode 0644 filtered by the process umask:
// the code asks for 0o644 and adds no extra restriction.
func TestAppendFileMode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("umask read via syscall.Umask is exercised on linux only")
	}
	// Read the current umask without leaving it changed. Tests in this
	// package do not run in parallel with this one, so the window is safe.
	old := syscall.Umask(0)
	syscall.Umask(old)
	// Pin a known umask for the duration of the test, then restore it.
	const umask = 0o022
	syscall.Umask(umask)
	t.Cleanup(func() { syscall.Umask(old) })

	l, dir := fixedLog(t)
	if err := l.Append(fixture("p-0001")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "placement-20261108.log")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o644&^umask); got != want {
		t.Fatalf("file mode = %#o, want %#o (0644 &^ umask %#o)", got, want, umask)
	}
	// Group/other read is kept: the log is meant to be readable by operators.
	if info.Mode().Perm()&0o044 == 0 {
		t.Errorf("file mode %#o is not group/other readable", info.Mode().Perm())
	}
	// Appending again must not change the mode of the existing file.
	if err := l.Append(fixture("p-0002")); err != nil {
		t.Fatal(err)
	}
	info2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info2.Mode().Perm() != info.Mode().Perm() {
		t.Errorf("mode changed on second append: %#o -> %#o", info.Mode().Perm(), info2.Mode().Perm())
	}
}
