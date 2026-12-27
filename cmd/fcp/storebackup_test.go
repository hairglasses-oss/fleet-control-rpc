package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func i64p(n int64) *int64 { return &n }

func TestStoreBackupLine(t *testing.T) {
	sha := "9249e670a1b2c3d4e5f60718293a4b5c6d7e8f90112233445566778899aabbcc"
	tests := []struct {
		name string
		in   *storeBackupV
		want string
	}{
		{"fresh both", &storeBackupV{
			Backup: &receiptV{State: "observed", AgeS: i64p(720), SHA256: sha},
			Drill:  &receiptV{State: "observed", AgeS: i64p(3 * 86400)},
		}, "store backup: 12m ago (sha 9249e670) drill: 3d ago"},
		{"backup stale", &storeBackupV{
			Backup: &receiptV{State: "observed", AgeS: i64p(3 * 3600), Stale: true, SHA256: sha},
			Drill:  &receiptV{State: "observed", AgeS: i64p(45)},
		}, "store backup: STALE 3h ago (sha 9249e670) drill: 45s ago"},
		{"drill stale", &storeBackupV{
			Backup: &receiptV{State: "observed", AgeS: i64p(60), SHA256: sha},
			Drill:  &receiptV{State: "observed", AgeS: i64p(9 * 86400), Stale: true},
		}, "store backup: 1m ago (sha 9249e670) drill: STALE 9d ago"},
		{"backup absent", &storeBackupV{
			Backup: &receiptV{State: "absent", Stale: true},
			Drill:  &receiptV{State: "absent", Stale: true},
		}, "store backup: ABSENT drill: ABSENT"},
		{"backup error", &storeBackupV{
			Backup: &receiptV{State: "error", Error: "invalid: sha256 is not 64 hex", Stale: true},
			Drill:  &receiptV{State: "absent"},
		}, "store backup: ERROR invalid: sha256 is not 64 hex drill: ABSENT"},
		{"observed without an age is an error, not 0", &storeBackupV{
			Backup: &receiptV{State: "observed"}, Drill: &receiptV{State: "absent"},
		}, "store backup: ERROR observed without age_s drill: ABSENT"},
		{"unknown state is an error", &storeBackupV{
			Backup: &receiptV{State: "weird"}, Drill: &receiptV{State: "absent"},
		}, "store backup: ERROR unknown state weird drill: ABSENT"},
		{"old controller", nil, "store backup: ? (the controller reports no store_backup)"},
		{"no receipt dir", &storeBackupV{}, "store backup: ? (the controller has no receipt directory)"},
		{"drill block missing", &storeBackupV{Backup: &receiptV{State: "absent"}}, "store backup: ABSENT drill: ?"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := storeBackupLine(tc.in); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestAgeText(t *testing.T) {
	for in, want := range map[int64]string{0: "0s", 59: "59s", 60: "1m", 3599: "59m", 3600: "1h", 86399: "23h", 86400: "1d", 259200: "3d"} {
		if got := ageText(in); got != want {
			t.Errorf("ageText(%d) = %q, want %q", in, got, want)
		}
	}
}

func fleetWithStoreBackup(sb string) string {
	return strings.Replace(fleetBody, `"advise_pick":"node-1"`, `"advise_pick":"node-1","store_backup":`+sb, 1)
}

// fcp fleet prints one store-backup line after the tables from the controller body.
func TestFleetPrintsStoreBackupLine(t *testing.T) {
	sb := `{"backup":{"state":"observed","age_s":720,"stale":false,"sha256":"9249e670a1b2c3d4e5f60718293a4b5c6d7e8f90112233445566778899aabbcc"},"drill":{"state":"observed","age_s":259200,"stale":false}}`
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, fleetWithStoreBackup(sb)}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "fleet")
	if code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	line := "store backup: 12m ago (sha 9249e670) drill: 3d ago"
	if strings.Count(out, "store backup:") != 1 || !strings.Contains(out, line) {
		t.Fatalf("output lacks the one line %q:\n%s", line, out)
	}
	// after the counts table, before the halt line
	if i, h := strings.Index(out, line), strings.Index(out, "halt:"); i < strings.Index(out, "PL-STOPPING") || i > h {
		t.Errorf("line is not between the counts table and halt:\n%s", out)
	}

	routes["GET /v1/fleet"] = spec{200, fleetWithStoreBackup(`{"backup":{"state":"absent","age_s":null,"stale":true},"drill":{"state":"error","error":"unreadable: permission denied","age_s":null,"stale":true}}`)}
	f = newFake(t, routes)
	_, out, _ = execCLI(t, f.srv.URL, nil, "fleet")
	if !strings.Contains(out, "store backup: ABSENT drill: ERROR unreadable: permission denied") {
		t.Errorf("absent/error output:\n%s", out)
	}

	// the base body has no store_backup: unknown, never a healthy line
	f = newFake(t, baseRoutes())
	_, out, _ = execCLI(t, f.srv.URL, nil, "fleet")
	if !strings.Contains(out, "store backup: ? (the controller reports no store_backup)") {
		t.Errorf("missing block output:\n%s", out)
	}
}

// --json passes the controller body through, store_backup included, with no extra line.
func TestJSONFleetKeepsStoreBackup(t *testing.T) {
	body := fleetWithStoreBackup(`{"backup":{"state":"absent","age_s":null,"stale":true},"drill":null}`)
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, body}
	f := newFake(t, routes)
	code, out, _ := execCLI(t, f.srv.URL, nil, "--json", "fleet")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	jsonEq(t, out, body)
	var d map[string]any
	if err := json.Unmarshal([]byte(out), &d); err != nil || d["store_backup"] == nil {
		t.Errorf("store_backup lost: %v %s", err, out)
	}
	if strings.Contains(out, "store backup:") {
		t.Error("--json output carries the text line")
	}
}
