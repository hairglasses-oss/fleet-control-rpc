package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	shaA = "9249e670a1b2c3d4e5f60718293a4b5c6d7e8f90112233445566778899aabbcc"
	shaB = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
)

func backupJSON(created time.Time) string {
	return `{"schema":1,"generation":"controller-20261108T012900Z.sqlite","sha256":"` + shaA +
		`","bytes":4096,"created_at":"` + created.UTC().Format(time.RFC3339) +
		`","integrity":"ok","uploaded":true,"offhost":"studio-host-2:.local/state/example-repo-backups/hourly"}`
}

func drillJSON(at time.Time) string {
	return `{"schema":1,"generation":"controller-20261108T012900Z.sqlite","sha256":"` + shaA +
		`","drilled_at":"` + at.UTC().Format(time.RFC3339) + `","boot":true,"tables_compared":14,"hosts":7,"binary_sha256":"` + shaB + `"}`
}

func writeReceipt(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func asJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestBackupOf: observed, the freshness edge, absent, and every invalid shape.
// Absent and invalid never read as age 0 and always read stale.
func TestBackupOf(t *testing.T) {
	now := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	tests := []struct {
		name      string
		body      string // "" = no file
		wantState string
		wantAge   *int64
		wantStale bool
		wantErr   string // substring
	}{
		{"fresh", backupJSON(now.Add(-12 * time.Minute)), "observed", i64(720), false, ""},
		{"exactly at the limit", backupJSON(now.Add(-backupFreshFor)), "observed", i64(7200), false, ""},
		{"one second past the limit", backupJSON(now.Add(-backupFreshFor - time.Second)), "observed", i64(7201), true, ""},
		{"three hours old", backupJSON(now.Add(-3 * time.Hour)), "observed", i64(10800), true, ""},
		{"clock skew inside the allowance reads age 0", backupJSON(now.Add(time.Minute)), "observed", i64(0), false, ""},
		{"absent", "", "absent", nil, true, ""},
		{"not json", "{nope", "error", nil, true, "invalid"},
		{"empty file", " ", "error", nil, true, "invalid"},
		{"wrong schema", strings.Replace(backupJSON(now), `"schema":1`, `"schema":2`, 1), "error", nil, true, "schema"},
		{"missing schema", strings.Replace(backupJSON(now), `"schema":1,`, ``, 1), "error", nil, true, "schema"},
		{"bad sha", strings.Replace(backupJSON(now), shaA, "abc", 1), "error", nil, true, "sha256"},
		{"upper-case sha", strings.Replace(backupJSON(now), shaA, strings.ToUpper(shaA), 1), "error", nil, true, "sha256"},
		{"zero bytes", strings.Replace(backupJSON(now), `"bytes":4096`, `"bytes":0`, 1), "error", nil, true, "bytes"},
		{"bad created_at", strings.Replace(backupJSON(now), now.UTC().Format(time.RFC3339), "yesterday", 1), "error", nil, true, "invalid"},
		{"integrity not ok", strings.Replace(backupJSON(now), `"integrity":"ok"`, `"integrity":"failed"`, 1), "error", nil, true, "integrity"},
		{"uploaded false", strings.Replace(backupJSON(now), `"uploaded":true`, `"uploaded":false`, 1), "error", nil, true, "uploaded"},
		{"created in the future", backupJSON(now.Add(time.Hour)), "error", nil, true, "future"},
		{"missing generation", strings.Replace(backupJSON(now), `"generation":"controller-20261108T012900Z.sqlite",`, ``, 1), "error", nil, true, "generation"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.body != "" {
				writeReceipt(t, dir, BackupReceiptFile, tc.body)
			}
			v := backupOf(dir, now)
			if v.State != tc.wantState || v.Stale != tc.wantStale {
				t.Fatalf("state %q stale %v, want %q %v (error %q)", v.State, v.Stale, tc.wantState, tc.wantStale, v.Error)
			}
			switch {
			case tc.wantAge == nil && v.AgeS != nil:
				t.Fatalf("age_s %d, want null", *v.AgeS)
			case tc.wantAge != nil && (v.AgeS == nil || *v.AgeS != *tc.wantAge):
				t.Fatalf("age_s %v, want %d", v.AgeS, *tc.wantAge)
			}
			if tc.wantErr != "" && !strings.Contains(v.Error, tc.wantErr) {
				t.Fatalf("error %q lacks %q", v.Error, tc.wantErr)
			}
			if tc.wantState != "observed" && (v.SHA256 != nil || v.CreatedAt != nil || v.Generation != nil) {
				t.Fatalf("receipt fields set on a %s block: %v", tc.wantState, asJSON(t, v))
			}
			if tc.wantState == "absent" && v.Error != "" {
				t.Fatalf("absent carries error text %q", v.Error)
			}
		})
	}
}

func i64(n int64) *int64 { return &n }

func TestBackupObservedJSON(t *testing.T) {
	now := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	writeReceipt(t, dir, BackupReceiptFile, backupJSON(now.Add(-12*time.Minute)))
	m := asJSON(t, backupOf(dir, now))
	want := map[string]any{
		"state": "observed", "age_s": 720.0, "stale": false, "generation": "controller-20261108T012900Z.sqlite",
		"sha256": shaA, "bytes": 4096.0, "created_at": "2026-11-08T01:18:00Z", "integrity": "ok", "uploaded": true,
		"offhost": "studio-host-2:.local/state/example-repo-backups/hourly",
	}
	if len(m) != len(want) {
		t.Errorf("keys %v, want %v", m, want)
	}
	for k, w := range want {
		if m[k] != w {
			t.Errorf("%s = %v, want %v", k, m[k], w)
		}
	}
	// offhost null stays null, never the empty string
	writeReceipt(t, dir, BackupReceiptFile, strings.Replace(backupJSON(now), `"offhost":"studio-host-2:.local/state/example-repo-backups/hourly"`, `"offhost":null`, 1))
	if m := asJSON(t, backupOf(dir, now)); m["state"] != "observed" || m["offhost"] != nil {
		t.Errorf("offhost null: %v", m)
	}
}

func TestBackupUnreadable(t *testing.T) {
	now := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	// a directory where the file should be
	if err := os.Mkdir(filepath.Join(dir, BackupReceiptFile), 0o700); err != nil {
		t.Fatal(err)
	}
	v := backupOf(dir, now)
	if v.State != "error" || v.AgeS != nil || !v.Stale || !strings.Contains(v.Error, "unreadable") {
		t.Errorf("directory receipt: %+v", v)
	}
	if strings.Contains(v.Error, dir) {
		t.Errorf("error text leaks the path: %q", v.Error)
	}
	// larger than the cap
	dir2 := t.TempDir()
	writeReceipt(t, dir2, BackupReceiptFile, strings.Repeat(" ", maxReceiptBytes+1))
	if v := backupOf(dir2, now); v.State != "error" || !strings.Contains(v.Error, "larger") {
		t.Errorf("oversize receipt: %+v", v)
	}
	// a symlink is not followed
	dir3 := t.TempDir()
	target := filepath.Join(dir3, "real.json")
	writeReceipt(t, dir3, "real.json", backupJSON(now))
	if err := os.Symlink(target, filepath.Join(dir3, BackupReceiptFile)); err != nil {
		t.Fatal(err)
	}
	if v := backupOf(dir3, now); v.State != "error" {
		t.Errorf("symlink receipt: %+v", v)
	}
}

func TestDrillOf(t *testing.T) {
	now := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	tests := []struct {
		name      string
		body      string
		wantState string
		wantStale bool
		wantErr   string
	}{
		{"three days old", drillJSON(now.Add(-72 * time.Hour)), "observed", false, ""},
		{"seven days old is fresh", drillJSON(now.Add(-7 * 24 * time.Hour)), "observed", false, ""},
		{"eight days and a minute is stale", drillJSON(now.Add(-8*24*time.Hour - time.Minute)), "observed", true, ""},
		{"nine days old is stale", drillJSON(now.Add(-9 * 24 * time.Hour)), "observed", true, ""},
		{"exactly at the limit", drillJSON(now.Add(-drillFreshFor)), "observed", false, ""},
		{"past the limit", drillJSON(now.Add(-drillFreshFor - time.Second)), "observed", true, ""},
		{"absent", "", "absent", true, ""},
		{"not json", "x", "error", true, "invalid"},
		{"boot false", strings.Replace(drillJSON(now), `"boot":true`, `"boot":false`, 1), "error", true, "boot"},
		{"boot missing", strings.Replace(drillJSON(now), `"boot":true,`, ``, 1), "error", true, "boot"},
		{"no tables compared", strings.Replace(drillJSON(now), `"tables_compared":14`, `"tables_compared":0`, 1), "error", true, "tables_compared"},
		{"hosts missing", strings.Replace(drillJSON(now), `"hosts":7,`, ``, 1), "error", true, "hosts"},
		{"binary sha bad", strings.Replace(drillJSON(now), shaB, "zz", 1), "error", true, "binary_sha256"},
		{"wrong schema", strings.Replace(drillJSON(now), `"schema":1`, `"schema":9`, 1), "error", true, "schema"},
		{"future", drillJSON(now.Add(time.Hour)), "error", true, "future"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.body != "" {
				writeReceipt(t, dir, DrillReceiptFile, tc.body)
			}
			v := drillOf(dir, now)
			if v.State != tc.wantState || v.Stale != tc.wantStale {
				t.Fatalf("state %q stale %v, want %q %v (error %q)", v.State, v.Stale, tc.wantState, tc.wantStale, v.Error)
			}
			if (v.State == "observed") != (v.AgeS != nil) {
				t.Fatalf("age_s %v with state %s", v.AgeS, v.State)
			}
			if tc.wantErr != "" && !strings.Contains(v.Error, tc.wantErr) {
				t.Fatalf("error %q lacks %q", v.Error, tc.wantErr)
			}
		})
	}
	dir := t.TempDir()
	writeReceipt(t, dir, DrillReceiptFile, drillJSON(now.Add(-72*time.Hour)))
	m := asJSON(t, drillOf(dir, now))
	if m["age_s"] != 259200.0 || m["hosts"] != 7.0 || m["tables_compared"] != 14.0 || m["boot"] != true || m["binary_sha256"] != shaB {
		t.Errorf("observed drill json: %v", m)
	}
}

// The two receipts are read independently: a good backup beside a bad drill.
func TestStoreBackupForMixed(t *testing.T) {
	now := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	writeReceipt(t, dir, BackupReceiptFile, backupJSON(now.Add(-time.Minute)))
	writeReceipt(t, dir, DrillReceiptFile, "{")
	s := &Server{BackupReceiptDir: dir}
	got := s.storeBackupFor(now)
	if got.Backup == nil || got.Backup.State != "observed" || got.Drill == nil || got.Drill.State != "error" {
		t.Fatalf("mixed: %+v / %+v", got.Backup, got.Drill)
	}
	// no directory configured: null, null
	if g := (&Server{}).storeBackupFor(now); g.Backup != nil || g.Drill != nil {
		t.Errorf("unconfigured: %+v", g)
	}
}

// GET /v1/fleet carries store_backup, never changes its status with it, and
// never reports an absent receipt as age 0.
func TestFleetStoreBackup(t *testing.T) {
	r := readFixture(t)
	dir := t.TempDir()
	r.srv.BackupReceiptDir = dir
	doc := getDoc(t, r, "/v1/fleet", addrMobile, 200)
	sb, ok := doc["store_backup"].(map[string]any)
	if !ok {
		t.Fatalf("store_backup missing or not an object: %v", doc["store_backup"])
	}
	for _, k := range []string{"backup", "drill"} {
		b := sb[k].(map[string]any)
		if b["state"] != "absent" || b["age_s"] != nil || b["stale"] != true {
			t.Errorf("%s with no file: %v", k, b)
		}
	}
	now := r.srv.now()
	writeReceipt(t, dir, BackupReceiptFile, backupJSON(now.Add(-12*time.Minute)))
	writeReceipt(t, dir, DrillReceiptFile, drillJSON(now.Add(-72*time.Hour)))
	doc = getDoc(t, r, "/v1/fleet", addrMobile, 200)
	sb = doc["store_backup"].(map[string]any)
	if b := sb["backup"].(map[string]any); b["state"] != "observed" || b["age_s"] != 720.0 || b["stale"] != false {
		t.Errorf("backup block: %v", b)
	}
	if d := sb["drill"].(map[string]any); d["state"] != "observed" || d["age_s"] != 259200.0 || d["stale"] != false {
		t.Errorf("drill block: %v", d)
	}
	// unreadable: still 200, state error
	writeReceipt(t, dir, BackupReceiptFile, "garbage")
	doc = getDoc(t, r, "/v1/fleet", addrMobile, 200)
	if b := doc["store_backup"].(map[string]any)["backup"].(map[string]any); b["state"] != "error" || b["age_s"] != nil || b["error"] == "" {
		t.Errorf("garbage receipt: %v", b)
	}
	// unconfigured: both null, still 200
	r.srv.BackupReceiptDir = ""
	doc = getDoc(t, r, "/v1/fleet", addrMobile, 200)
	sb = doc["store_backup"].(map[string]any)
	if sb["backup"] != nil || sb["drill"] != nil {
		t.Errorf("unconfigured: %v", sb)
	}
}
