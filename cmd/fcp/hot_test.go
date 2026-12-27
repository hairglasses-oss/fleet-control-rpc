package main

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func hotOf(t *testing.T, js string) *hotV {
	t.Helper()
	var h hotV
	if err := json.Unmarshal([]byte(js), &h); err != nil {
		t.Fatal(err)
	}
	return &h
}

func ent(pid int, comm string, cpu, etimes string) string {
	return `{"pid":` + itoa(pid) + `,"cpu_pct":` + cpu + `,"comm":` + comm + `,"etimes":` + etimes + `}`
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestHotCell(t *testing.T) {
	h31 := "111600" // 31 h
	tests := []struct {
		name, js, want string
	}{
		{"nil object", ``, "?"},
		{"absent", `{"state":"absent","count":null,"top":null,"stale":false}`, "?"},
		{"error", `{"state":"error","count":null,"top":null,"stale":false}`, "err"},
		{"observed zero", `{"state":"observed","count":0,"top":[],"stale":false}`, "0"},
		{"observed zero stale", `{"state":"observed","count":0,"top":[],"stale":true}`, "0!"},
		{"observed with null count", `{"state":"observed","count":null,"top":[],"stale":false}`, "?"},
		{"error stale", `{"state":"error","count":null,"top":null,"stale":true}`, "err!"},
		{
			"codex and other with age", `{"state":"observed","count":3,"top":[` + ent(12345, `"codex"`, "98", h31) + `,` + ent(2, `"bash"`, "60", "100000") + `,` + ent(3, `"node"`, "50", "100000") + `],"stale":false}`,
			"codex:1 (pid 12345 98% 31h) other:2",
		},
		{"age at 48h and over", `{"state":"observed","count":1,"top":[` + ent(9, `"codex"`, "98", "187412") + `],"stale":false}`, "codex:1 (pid 9 98% 2d4h) other:0"},
		{"age just under 48h", `{"state":"observed","count":1,"top":[` + ent(9, `"codex"`, "98", "172799") + `],"stale":false}`, "codex:1 (pid 9 98% 47h) other:0"},
		{"null etimes", `{"state":"observed","count":1,"top":[` + ent(9, `"codex"`, "98", "null") + `],"stale":false}`, "codex:1 (pid 9 98% ?) other:0"},
		{"null cpu", `{"state":"observed","count":1,"top":[` + ent(9, `"codex"`, "null", h31) + `],"stale":false}`, "codex:1 (pid 9 ? 31h) other:0"},
		{"codex prefix and hottest wins", `{"state":"observed","count":2,"top":[` + ent(8, `"codex-x"`, "40", h31) + `,` + ent(9, `"codex"`, "90", "90000") + `],"stale":false}`, "codex:2 (pid 9 90% 25h) other:0"},
		{"no codex", `{"state":"observed","count":1,"top":[` + ent(5, `"bash"`, "97", h31) + `],"stale":false}`, "codex:0 other:1"},
		{"null comm is other", `{"state":"observed","count":1,"top":[` + ent(5, `null`, "97", h31) + `],"stale":false}`, "codex:0 other:1"},
		{"count over top gets plus", `{"state":"observed","count":36,"top":[` + ent(5, `"bash"`, "97", h31) + `],"stale":false}`, "codex:0 other:1+"},
		{"stale gets bang", `{"state":"observed","count":1,"top":[` + ent(5, `"codex"`, "97", h31) + `],"stale":true}`, "codex:1 (pid 5 97% 31h) other:0!"},
		{"count with no parsed top", `{"state":"observed","count":4,"top":[],"stale":false}`, "codex:0 other:0+"},
		{"young window on a quiet host", `{"state":"observed","count":0,"top":[],"young_count":2,"stale":false}`, "0 young:2"},
		{"young window zero adds nothing", `{"state":"observed","count":0,"top":[],"young_count":0,"stale":false}`, "0"},
		{"young before the bang", `{"state":"observed","count":1,"top":[` + ent(5, `"bash"`, "97", h31) + `],"young_count":3,"stale":true}`, "codex:0 other:1 young:3!"},
		{"young ignored on error", `{"state":"error","count":null,"top":null,"young_count":3,"stale":false}`, "err"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := fleetHost{}
			if tc.js != "" {
				h.Hotproc = hotOf(t, tc.js)
			}
			if got := h.hotCell(); got != tc.want {
				t.Errorf("hotCell = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestHotColumnAfterSessions: the table has HOT right after SESSIONS and the
// cell for a host with a hotproc object renders in that column.
func TestHotColumnAfterSessions(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[
	  {"hid":"h1","state":"active","verified":true,"sessions":{"count":2,"stale":false},"hotproc":{"state":"observed","count":3,"top":[` +
		ent(12345, `"codex"`, "98", "111600") + `,` + ent(2, `"bash"`, "60", "100000") + `,` + ent(3, `"node"`, "50", "100000") + `],"stale":false}}]}`}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "fleet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	lines := strings.Split(out, "\n")
	hdr := strings.Fields(lines[0])
	var i int
	for i = range hdr {
		if hdr[i] == "SESSIONS" {
			break
		}
	}
	if hdr[i+1] != "HOT" {
		t.Fatalf("header %q: HOT does not follow SESSIONS", hdr)
	}
	if !regexp.MustCompile(` 2 +codex:1 \(pid 12345 98% 31h\) other:2 +\?`).MatchString(lines[1]) {
		t.Errorf("row %q lacks the HOT cell after SESSIONS", lines[1])
	}
}

// TestJSONFleetKeepsHotproc: --json passes the controller body through.
func TestJSONFleetKeepsHotproc(t *testing.T) {
	routes := baseRoutes()
	body := `{"schema":"fleet.snapshot.v1","hosts":[{"hid":"h1","hotproc":{"state":"absent","count":null,"top":null,"stale":false}}]}`
	routes["GET /v1/fleet"] = spec{200, body}
	f := newFake(t, routes)
	code, out, _ := execCLI(t, f.srv.URL, nil, "--json", "fleet")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	jsonEq(t, out, body)
}
