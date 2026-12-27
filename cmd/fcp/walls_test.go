package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func wallHost(t *testing.T, js string) fleetHost {
	t.Helper()
	var h fleetHost
	if js == "" {
		return h
	}
	if err := json.Unmarshal([]byte(`{"hid":"h","codexwall":`+js+`}`), &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func wallBlock(state string, stale bool, counts string, threads ...string) string {
	st := "false"
	if stale {
		st = "true"
	}
	c := "null"
	if counts != "" {
		c = counts
	}
	return `{"state":"` + state + `","stale":` + st + `,"counts":` + c + `,"threads":[` + strings.Join(threads, ",") + `]}`
}

func wthr(home, state, resets string) string {
	r := "null"
	if resets != "" {
		r = `"` + resets + `"`
	}
	return `{"home":"` + home + `","state":"` + state + `","resets_at":` + r + `}`
}

const (
	wc0   = `{"stopped_at_wall":0,"walled_open":0,"wall_passed":0}`
	wc3   = `{"stopped_at_wall":3,"walled_open":0,"wall_passed":0}`
	wc111 = `{"stopped_at_wall":1,"walled_open":1,"wall_passed":1}`
)

func TestWallCell(t *testing.T) {
	// 2026-11-14T01:02:00Z is Friday 5:02 PM Pacific (PST).
	tests := []struct{ name, js, want string }{
		{"older controller without the field", ``, "?"},
		{"absent", `{"state":"absent","stale":false,"counts":null,"threads":null}`, "?"},
		{"error", `{"state":"error","stale":false,"counts":null,"threads":null}`, "err"},
		{"error stale", `{"state":"error","stale":true,"counts":null,"threads":null}`, "err!"},
		{"observed with no counts is not zero", wallBlock("observed", false, ""), "?"},
		{"observed zero walled", wallBlock("observed", false, wc0), "-"},
		{"observed zero walled but stale", wallBlock("observed", true, wc0), "-!"},
		{"three stopped, one home", wallBlock("observed", false, wc3, wthr("codex-acct-01", "stopped_at_wall", "2026-11-14T01:02:00Z")), "3 stop acct-01 until Fri 5:02 PM"},
		{"soonest reset home wins", wallBlock("observed", false, wc3,
			wthr("codex-acct-02", "stopped_at_wall", "2026-11-15T01:02:00Z"),
			wthr("codex-acct-01", "stopped_at_wall", "2026-11-14T01:02:00Z"),
			wthr(".codex", "stopped_at_wall", "2026-11-16T01:02:00Z")), "3 stop acct-01 until Fri 5:02 PM"},
		{"a null reset never beats a known one", wallBlock("observed", false, wc3,
			wthr("codex-acct-02", "stopped_at_wall", ""),
			wthr("codex-acct-01", "stopped_at_wall", "2026-11-14T01:02:00Z")), "3 stop acct-01 until Fri 5:02 PM"},
		{"no reset known", wallBlock("observed", false, wc3, wthr("codex-acct-02", "stopped_at_wall", "")), "3 stop acct-02 until ?"},
		{"default home", wallBlock("observed", false, wc3, wthr(".codex", "stopped_at_wall", "2026-11-14T01:02:00Z")), "3 stop default until Fri 5:02 PM"},
		{"stopped, open and passed", wallBlock("observed", false, wc111, wthr("codex-acct-01", "stopped_at_wall", "2026-11-14T01:02:00Z")), "1 stop acct-01 until Fri 5:02 PM +1 open +1 passed"},
		{"only open", wallBlock("observed", false, `{"stopped_at_wall":0,"walled_open":2,"wall_passed":0}`), "2 open"},
		{"open and passed", wallBlock("observed", false, `{"stopped_at_wall":0,"walled_open":2,"wall_passed":1}`), "2 open +1 passed"},
		{"only passed", wallBlock("observed", false, `{"stopped_at_wall":0,"walled_open":0,"wall_passed":4}`), "4 passed"},
		{"stale stop", wallBlock("observed", true, wc3, wthr("codex-acct-01", "stopped_at_wall", "2026-11-14T01:02:00Z")), "3 stop acct-01 until Fri 5:02 PM!"},
		{"a partial counts object is unknown", wallBlock("observed", false, `{"stopped_at_wall":1}`), "?"},
		{"zero walled with unread files is not none", `{"state":"observed","stale":false,"files_capped":680,"counts":` + wc0 + `,"threads":[]}`, "? 680 unread"},
		{"stopped with unread files says so", `{"state":"observed","stale":false,"files_capped":7,"counts":` + wc3 + `,"threads":[` + wthr("codex-acct-01", "stopped_at_wall", "2026-11-14T01:02:00Z") + `]}`, "3 stop acct-01 until Fri 5:02 PM +7 unread"},
	}
	for _, tt := range tests {
		if got := wallHost(t, tt.js).wallCell(); got != tt.want {
			t.Errorf("%s: wallCell = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestWallColumnAfterSync(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[
	  {"hid":"h1","state":"active","verified":true,"codexwall":` + wallBlock("observed", false, wc3, wthr("codex-acct-01", "stopped_at_wall", "2026-11-14T01:02:00Z")) + `},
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
		if hdr[i] == "SYNC" {
			break
		}
	}
	if hdr[i+1] != "WALL" {
		t.Fatalf("header %q: WALL does not follow SYNC", hdr)
	}
	if !strings.Contains(lines[1], "3 stop acct-01 until Fri 5:02 PM") {
		t.Errorf("row %q lacks the WALL cell", lines[1])
	}
	if strings.Contains(lines[2], "stop") {
		t.Errorf("a host that reports nothing must not show a wall: %q", lines[2])
	}
}

const wallsBody = `{"schema":"fleet.codex-walls.v1","generated_at":"2026-11-13T19:00:00Z",
 "complete":false,"incomplete":[{"hid":"node-2","reason":"absent:no_codexwall_state"},{"hid":"node-4","reason":"stale"}],"not_reporting":["workstation-alpha"],
 "hosts":[{"hid":"node-1","state":"observed","stale":false,"truncated":0},{"hid":"node-2","state":"absent","stale":false,"truncated":0},
          {"hid":"node-3","state":"error","reason":"timeout","stale":false,"truncated":0},{"hid":"node-4","state":"observed","stale":true,"truncated":2,"files_capped":5}],
 "threads":[
  {"hid":"node-1","home":"codex-acct-01","thread":"019e0000-0000-7000-8000-000000000001","cwd":"~/proj/a","state":"stopped_at_wall","wall_at":"2026-11-13T16:40:00Z","resets_at":"2026-11-14T01:02:00Z","last_row_at":"2026-11-13T16:40:05Z","stale":false},
  {"hid":"node-1","home":"codex-acct-01","thread":"019e0000-0000-7000-8000-000000000003","cwd":"~","state":"stopped_at_wall","wall_at":"2026-11-13T16:30:00Z","resets_at":"2026-11-14T01:02:00Z","resets_from":"home","last_row_at":"2026-11-13T16:30:01Z","stale":false},
  {"hid":"node-1","home":".codex","thread":"019e0000-0000-7000-8000-000000000002","cwd":null,"state":"wall_passed","wall_at":"2026-11-11T00:00:00Z","resets_at":null,"last_row_at":null,"stale":true}]}`

func TestWallsCommand(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/codex/walls"] = spec{200, wallsBody}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "walls")
	if code != exitUnknown || !strings.Contains(errOut, "walls list incomplete: node-2 (absent:no_codexwall_state), node-4 (stale)") {
		t.Fatalf("an incomplete list must exit %d naming each host: exit %d stderr %q", exitUnknown, code, errOut)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("output:\n%s", out)
	}
	if strings.Fields(lines[0])[0] != "HOST" {
		t.Errorf("header: %q", lines[0])
	}
	r1 := strings.Join(strings.Fields(lines[1]), " ")
	if r1 != "node-1 acct-01 019e0000-0000 stopped_at_wall 2h20m Fri 5:02 PM PST ~/proj/a" {
		t.Errorf("row 1: %q", r1)
	}
	rh := strings.Join(strings.Fields(lines[2]), " ")
	if rh != "node-1 acct-01 019e0000-0000 stopped_at_wall 2h30m Fri 5:02 PM PST (home) ~" {
		t.Errorf("row with a borrowed reset must say (home): %q", rh)
	}
	r2 := strings.Join(strings.Fields(lines[3]), " ")
	if r2 != "node-1 default 019e0000-0000 wall_passed! 2d19h ? ?" {
		t.Errorf("row 2 (null reset and cwd stay ?): %q", r2)
	}
	if lines[4] != "not known: node-2 (no report), node-3 (err timeout), node-4 (stale), node-4 (+2 threads not listed), node-4 (5 rollouts not read yet)" {
		t.Errorf("hosts without an answer must be named: %q", lines[3])
	}
}

func TestWallsEmptyListIsNotAnAllClear(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/codex/walls"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[{"hid":"node-2","state":"absent"}],"threads":[]}`}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "walls")
	if code != exitUnknown || !strings.Contains(errOut, "controller sent no complete flag") || !strings.Contains(out, "no walled threads reported") || !strings.Contains(out, "not known: node-2 (no report)") {
		t.Fatalf("exit %d out %q", code, out)
	}
}

func TestWallsJSONOlderControllerAndUsage(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/codex/walls"] = spec{200, wallsBody}
	f := newFake(t, routes)
	code, out, _ := execCLI(t, f.srv.URL, nil, "--json", "walls")
	if code != exitUnknown {
		t.Fatalf("--json on an incomplete list: exit %d, want %d", code, exitUnknown)
	}
	jsonEq(t, out, wallsBody)
	if code, _, _ := execCLI(t, f.srv.URL, nil, "walls", "extra"); code != exitUsage {
		t.Fatalf("extra argument: exit %d, want %d", code, exitUsage)
	}
	old := newFake(t, baseRoutes()) // an older controller has no such route
	if code, _, errOut := execCLI(t, old.srv.URL, nil, "walls"); code == 0 {
		t.Fatalf("an older controller must not read as an empty list (stderr %q)", errOut)
	}
}

// TestWallsCompleteExitsZero: only complete true is exit 0, in text and --json.
func TestWallsCompleteExitsZero(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/codex/walls"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","complete":true,"incomplete":[],"not_reporting":[],
	 "hosts":[{"hid":"node-1","state":"observed","stale":false,"truncated":0,"files_capped":0}],"threads":[]}`}
	f := newFake(t, routes)
	for _, args := range [][]string{{"walls"}, {"--json", "walls"}} {
		if code, out, errOut := execCLI(t, f.srv.URL, nil, args...); code != 0 {
			t.Fatalf("%v: exit %d out %q err %q", args, code, out, errOut)
		}
	}
	routes["GET /v1/codex/walls"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","complete":false,"incomplete":[],"hosts":[],"threads":[]}`}
	g := newFake(t, routes)
	if code, _, errOut := execCLI(t, g.srv.URL, nil, "walls"); code != exitUnknown || !strings.Contains(errOut, "no host reports") {
		t.Fatalf("complete false with no gaps: exit %d err %q", code, errOut)
	}
}

func TestWallAge(t *testing.T) {
	ref := time.Date(2026, 11, 13, 19, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{
		"2026-11-13T18:59:30Z": "<1m", "2026-11-13T18:15:00Z": "45m", "2026-11-13T16:40:00Z": "2h20m",
		"2026-11-11T00:00:00Z": "2d19h", "2026-11-14T00:00:00Z": "<1m", "junk": "?",
	} {
		if got := wallAge(in, ref, true); got != want {
			t.Errorf("wallAge(%q) = %q, want %q", in, got, want)
		}
	}
	if wallAge("2026-11-13T18:00:00Z", ref, false) != "?" {
		t.Error("no reference time must read ?")
	}
}
