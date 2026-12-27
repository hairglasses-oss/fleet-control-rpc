package evidence

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var t0 = time.Date(2026, 11, 8, 3, 4, 5, 6, time.UTC)

func fixture(id string) model.Placement {
	return model.Placement{
		PlacementID: id,
		Kind:        "job",
		State:       model.PlRunning,
		Request: model.Request{
			Schema: model.SchemaRun,
			Kind:   "job",
			Cmd:    []string{"make", "ci"},
			Env:    map[string]string{"REF_A": "plain-a", "REF_B": "op://hg-fleet/item/field"},
		},
		Launch: &agent.LaunchResult{
			Schema: agent.SchemaLaunch,
			Unit:   "job-" + id + ".scope",
			State:  "started",
			Argv: []string{
				"systemd-run", "--user", "--scope", "--unit=job-" + id + ".scope",
				"-p", "MemoryMax=1", "--", "env", "REF_A=plain-a", "REF_B=op://hg-fleet/item/field",
				"tmux", "new-session", "make ci",
			},
			SliceArgv: []string{"systemctl", "--user", "set-property", "--runtime", "x.slice", "MemoryMax=1"},
		},
	}
}

func fixedLog(t *testing.T) (*Log, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sub", "evidence")
	return &Log{Dir: dir, Now: func() time.Time { return t0 }}, dir
}

func readLines(t *testing.T, path string) [][]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n"))
}

func TestAppendTwoLines(t *testing.T) {
	l, dir := fixedLog(t)
	if err := l.Append(fixture("p-0001")); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(fixture("p-0002")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "placement-20261108.log")
	lines := readLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	for i, ln := range lines {
		var got struct {
			At        string          `json:"at"`
			Placement model.Placement `json:"placement"`
		}
		if err := json.Unmarshal(ln, &got); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		if want := t0.Format(time.RFC3339Nano); got.At != want {
			t.Errorf("at = %q, want %q", got.At, want)
		}
		if want := []string{"p-0001", "p-0002"}[i]; got.Placement.PlacementID != want {
			t.Errorf("line %d id = %q, want %q", i, got.Placement.PlacementID, want)
		}
		if !reflectEqualStrings(got.Placement.Request.Cmd, []string{"make", "ci"}) {
			t.Errorf("Cmd = %v, want kept", got.Placement.Request.Cmd)
		}
	}
	info, err := os.Stat(path)
	// The process umask may clear bits, so assert no bit beyond 0644 and owner rw.
	if err != nil || info.Mode().Perm()&^0o644 != 0 || info.Mode().Perm()&0o600 != 0o600 {
		t.Errorf("mode = %v err = %v, want within 0644 with owner rw", info.Mode().Perm(), err)
	}
	n, err := l.Count(t0)
	if err != nil || n != 2 {
		t.Errorf("Count = %d err = %v, want 2", n, err)
	}
}

func reflectEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRedaction(t *testing.T) {
	l, dir := fixedLog(t)
	in := fixture("p-0001")
	if err := l.Append(in); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "placement-20261108.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"plain-a", "op://hg-fleet/item/field"} {
		if bytes.Contains(raw, []byte(leak)) {
			t.Errorf("file contains %q", leak)
		}
	}
	var got struct {
		Placement model.Placement `json:"placement"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &got); err != nil {
		t.Fatal(err)
	}
	env := got.Placement.Request.Env
	if len(env) != 2 || env["REF_A"] != "<redacted>" || env["REF_B"] != "<redacted>" {
		t.Errorf("env = %v", env)
	}
	argv := got.Placement.Launch.Argv
	want := []string{
		"systemd-run", "--user", "--scope", "--unit=job-p-0001.scope",
		"-p", "MemoryMax=1", "--", "env", "REF_A=<redacted>", "REF_B=<redacted>",
		"tmux", "new-session", "make ci",
	}
	if !reflectEqualStrings(argv, want) {
		t.Errorf("argv = %v, want %v", argv, want)
	}
	if !reflectEqualStrings(got.Placement.Launch.SliceArgv, in.Launch.SliceArgv) {
		t.Errorf("slice argv changed: %v", got.Placement.Launch.SliceArgv)
	}
	// The caller's value is untouched.
	if in.Request.Env["REF_A"] != "plain-a" || in.Launch.Argv[8] != "REF_A=plain-a" {
		t.Error("Append mutated its input")
	}
}

func TestNoLaunchNoEnv(t *testing.T) {
	l, dir := fixedLog(t)
	if err := l.Append(model.Placement{PlacementID: "p-0003", State: model.PlQueued}); err != nil {
		t.Fatal(err)
	}
	if lines := readLines(t, filepath.Join(dir, "placement-20261108.log")); len(lines) != 1 {
		t.Fatalf("lines = %d", len(lines))
	}
}

func TestDayRollover(t *testing.T) {
	dir := t.TempDir()
	cur := time.Date(2026, 11, 8, 23, 59, 59, 0, time.UTC)
	l := &Log{Dir: dir, Now: func() time.Time { return cur }}
	if err := l.Append(fixture("p-0001")); err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(2 * time.Second)
	if err := l.Append(fixture("p-0002")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"placement-20261108.log", "placement-20261109.log"} {
		if lines := readLines(t, filepath.Join(dir, name)); len(lines) != 1 {
			t.Errorf("%s: %d lines, want 1", name, len(lines))
		}
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 {
		t.Errorf("files = %d, want 2", len(ents))
	}
}

func TestCount(t *testing.T) {
	l, _ := fixedLog(t)
	day := t0
	if n, err := l.Count(day); err != nil || n != 0 {
		t.Fatalf("absent: n = %d err = %v", n, err)
	}
	for _, id := range []string{"p-0001", "p-0002", "p-0003"} {
		if err := l.Append(fixture(id)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := l.Count(day); err != nil || n != 3 {
		t.Errorf("n = %d err = %v, want 3", n, err)
	}
	if n, err := l.Count(day.Add(24 * time.Hour)); err != nil || n != 0 {
		t.Errorf("next day: n = %d err = %v, want 0", n, err)
	}
}

func TestAppendKeepsEarlierBytes(t *testing.T) {
	l, dir := fixedLog(t)
	if err := l.Append(fixture("p-0001")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "placement-20261108.log")
	first, _ := os.ReadFile(path)
	if err := l.Append(fixture("p-0002")); err != nil {
		t.Fatal(err)
	}
	all, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(all), string(first)) {
		t.Error("existing line was rewritten")
	}
}
