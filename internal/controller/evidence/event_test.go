package evidence

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAppendEventWritesKindDayFile(t *testing.T) {
	// 2026-11-08 02:04:05 +05:00 is 2026-11-07 21:04:05 UTC.
	local := time.Date(2026, 11, 8, 2, 4, 5, 0, time.FixedZone("UTC+5", 5*60*60))
	dir := filepath.Join(t.TempDir(), "evidence")
	l := &Log{Dir: dir, Now: func() time.Time { return local }}
	for _, hid := range []string{"node-1", "node-2"} {
		if err := l.AppendEvent("drain", map[string]string{"hid": hid}); err != nil {
			t.Fatal(err)
		}
	}
	lines := readLines(t, filepath.Join(dir, "drain-20261107.log"))
	if len(lines) != 2 {
		t.Fatalf("lines %d, want 2", len(lines))
	}
	var got struct {
		At    string            `json:"at"`
		Event map[string]string `json:"event"`
	}
	if err := json.Unmarshal(lines[1], &got); err != nil {
		t.Fatal(err)
	}
	if got.At != "2026-11-07T21:04:05Z" || got.Event["hid"] != "node-2" {
		t.Errorf("line %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "placement-20261107.log")); err == nil {
		t.Error("an event line landed in the placement log")
	}
}

func TestAppendEventRejectsUnsafeKinds(t *testing.T) {
	dir := t.TempDir()
	l := &Log{Dir: dir, Now: func() time.Time { return time.Unix(0, 0) }}
	for _, kind := range []string{"", "../x", "a/b", "Drain", "placement", "drain log", "1drain"} {
		if err := l.AppendEvent(kind, "x"); err == nil {
			t.Errorf("kind %q accepted", kind)
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("files written for rejected kinds: %v", ents)
	}
}
