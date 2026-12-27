package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func syncOf(t *testing.T, js string) fleetHost {
	t.Helper()
	var h fleetHost
	if js == "" {
		return h
	}
	if err := json.Unmarshal([]byte(`{"hid":"h","gitsync":`+js+`}`), &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func co(name, state, sync, fetch, behind, age string) string {
	ahead := "0"
	if behind == "null" {
		ahead = "null"
	}
	return coA(name, state, sync, fetch, behind, ahead, age)
}

func coA(name, state, sync, fetch, behind, ahead, age string) string {
	return `{"name":"` + name + `","state":"` + state + `","behind":` + behind + `,"ahead":` + ahead + `,"origin_main_age_s":` + age +
		`,"fetch_probe":{"verdict":"` + fetch + `"},"sync":"` + sync + `"}`
}

func block(state string, stale bool, cos ...string) string {
	st := "false"
	if stale {
		st = "true"
	}
	return `{"state":"` + state + `","stale":` + st + `,"checkouts":[` + strings.Join(cos, ",") + `]}`
}

func TestSyncCell(t *testing.T) {
	cur := co("claude-tools", "ok", "current", "ok", "0", "60")
	tests := []struct{ name, js, want string }{
		{"older controller without the field", ``, "?"},
		{"absent", `{"state":"absent","stale":false,"checkouts":null}`, "?"},
		{"error", `{"state":"error","stale":false,"checkouts":null}`, "err"},
		{"error stale", `{"state":"error","stale":true,"checkouts":null}`, "err!"},
		{"observed with no rows is not ok", block("observed", false), "?"},
		{"all current", block("observed", false, cur, co("webapp", "ok", "current", "ok", "0", "5")), "ok"},
		{"all current but stale reading", block("observed", true, cur), "ok!"},
		{"behind", block("observed", false, cur, co("webapp", "ok", "behind", "ok", "4", "7300")), "webapp BEHIND -4/+0 origin 2h"},
		{"behind under an hour", block("observed", false, co("scripts", "ok", "behind", "ok", "1", "30")), "scripts BEHIND -1/+0 origin <1h"},
		{"behind with unknown age", block("observed", false, co("scripts", "ok", "behind", "ok", "2", "null")), "scripts BEHIND -2/+0 origin ?"},
		{"fetch hang", block("observed", false, co("claude-tools", "ok", "fetch-failed", "fetch-auth-hang", "0", "60")), "tools fetch-auth-hang -0/+0 origin <1h"},
		{"fetch failure outranks behind", block("observed", false, co("webapp", "ok", "behind", "ok", "9", "9000"), co("claude-tools", "ok", "fetch-failed", "network-down", "0", "60")), "tools network-down -0/+0 origin <1h"},
		{"remote ahead shows the ref age, not the meaningless 0 counts", block("observed", false, cur, co("claude-tools", "ok", "remote-ahead", "ok", "0", "9000")), "tools REMOTE-AHEAD origin 2h"},
		{"behind outranks remote-ahead", block("observed", false, co("claude-tools", "ok", "remote-ahead", "ok", "0", "60"), co("scripts", "ok", "behind", "ok", "1", "60")), "scripts BEHIND -1/+0 origin <1h"},
		{"fetch failure outranks remote-ahead", block("observed", false, co("claude-tools", "ok", "remote-ahead", "ok", "0", "60"), co("scripts", "ok", "fetch-failed", "network-down", "0", "60")), "scripts network-down -0/+0 origin <1h"},
		{"remote-ahead outranks unknown", block("observed", false, co("a", "absent", "unknown", "pending", "null", "null"), co("claude-tools", "ok", "remote-ahead", "ok", "0", "60")), "tools REMOTE-AHEAD origin <1h"},
		{"most behind wins among equals", block("observed", false, co("a", "ok", "behind", "ok", "2", "60"), co("b", "ok", "behind", "ok", "7", "60")), "b BEHIND -7/+0 origin <1h"},
		{"unknown ranks above current", block("observed", false, cur, co("scripts", "ok", "unknown", "pending", "null", "null")), "scripts ?"},
		{"absent checkout", block("observed", false, cur, co("scripts", "absent", "unknown", "-", "null", "null")), "scripts absent"},
		{"errored checkout", block("observed", false, co("scripts", "error", "unknown", "-", "null", "null")), "scripts err"},
		{"stale fetch failure", block("observed", true, co("scripts", "ok", "fetch-failed", "fetch-auth-hang", "0", "null")), "scripts fetch-auth-hang -0/+0 origin ?!"},
		{"long name is cut", block("observed", false, co("abcdefghijklmnopqrstuvwxyz", "ok", "behind", "ok", "1", "60")), "abcdefghijkl BEHIND -1/+0 origin <1h"},
		{"ahead and behind both shown", block("observed", false, coA("x", "ok", "behind", "ok", "2", "3", "60")), "x BEHIND -2/+3 origin <1h"},
		{"unread ahead is ?, never 0", block("observed", false, coA("x", "ok", "behind", "ok", "2", "null", "60")), "x BEHIND -2/+? origin <1h"},
		{"fetch failure with unread counts", block("observed", false, coA("x", "ok", "fetch-failed", "network-down", "null", "null", "null")), "x network-down -?/+? origin ?"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := syncOf(t, tc.js).syncCell(); got != tc.want {
				t.Errorf("syncCell = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSyncColumnAfterHot: the table has SYNC right after HOT and a host whose
// controller sends gitsync gets its cell there.
func TestSyncColumnAfterHot(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[
	  {"hid":"h1","state":"active","verified":true,"gitsync":` + block("observed", false, co("webapp", "ok", "behind", "ok", "4", "7300")) + `},
	  {"hid":"h2","state":"active","verified":true}]}`}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "fleet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	lines := strings.Split(out, "\n")
	hdr := strings.Fields(lines[0])
	i := 0
	for i = range hdr {
		if hdr[i] == "HOT" {
			break
		}
	}
	if hdr[i+1] != "SYNC" {
		t.Fatalf("header %q: SYNC does not follow HOT", hdr)
	}
	if !strings.Contains(lines[1], "webapp BEHIND -4/+0 origin 2h") {
		t.Errorf("row %q lacks the SYNC cell", lines[1])
	}
}

// TestJSONFleetKeepsGitsync: --json passes the controller body through.
func TestJSONFleetKeepsGitsync(t *testing.T) {
	routes := baseRoutes()
	body := `{"schema":"fleet.snapshot.v1","hosts":[{"hid":"h1","gitsync":{"state":"absent","stale":false,"checkouts":null}}]}`
	routes["GET /v1/fleet"] = spec{200, body}
	f := newFake(t, routes)
	code, out, _ := execCLI(t, f.srv.URL, nil, "--json", "fleet")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	jsonEq(t, out, body)
}
