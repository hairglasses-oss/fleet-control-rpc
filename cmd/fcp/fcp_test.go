package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type hit struct{ method, path, query, body string }

type spec struct {
	status int
	body   string
}

type fake struct {
	srv    *httptest.Server
	mu     sync.Mutex
	hits   []hit
	routes map[string]spec
}

func newFake(t *testing.T, routes map[string]spec) *fake {
	t.Helper()
	f := &fake{routes: routes}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b bytes.Buffer
		_, _ = b.ReadFrom(r.Body)
		f.mu.Lock()
		f.hits = append(f.hits, hit{r.Method, r.URL.Path, r.URL.RawQuery, b.String()})
		f.mu.Unlock()
		sp, ok := f.routes[r.Method+" "+r.URL.Path]
		if !ok {
			sp = spec{404, `{"error":"no route"}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(sp.status)
		_, _ = w.Write([]byte(sp.body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hits)
}

var t0 = time.Date(2026, 11, 13, 19, 0, 0, 0, time.UTC) // 11:00 AM PST

func execCLI(t *testing.T, url string, env map[string]string, args ...string) (int, string, string) {
	t.Helper()
	var o, e bytes.Buffer
	getenv := func(k string) string { return env[k] }
	if url != "" {
		args = append([]string{"--url", url}, args...)
	}
	code := runAt(args, &o, &e, getenv, func() time.Time { return t0 }, &http.Client{})
	return code, o.String(), e.String()
}

const (
	fleetBody = `{"schema":"fleet.snapshot.v1","generated_at":"2026-11-13T19:00:00Z","counts":{"hosts":1,"fresh":1,"stale":0,"never":0,"sessions":3,"sessions_stale":0,"placements_active":2,"placements_queued":1,"placements_stopping":0},"advise_pick":"node-1","hosts":[{"hid":"node-1","state":"active","verified":true,"excluded":false,"load":{"load1":3.5,"nproc":8,"cpu_some_avg10":12.34,"fresh":true},"seats":{"total":4,"leased":1,"free":3},"sessions":{"count":3,"stale":false},"providers":{"claude":{"state":"ok"},"codex":{"state":"walled"}},"freshness":"FRESH","heartbeat_at":"2026-11-13T18:59:30Z"}]}`
	haltBody  = `{"schema":"fleet.halt.v1","halted":false,"placements_refused":false,"fleet_steer_halt":{"state":"clear"}}`
	resolveAg = `{"schema":"fleet.resolve.v1","name":"node-1","match":"one","matched_on":"hid","host":{"hid":"node-1-canon","registry_name":"studio-host","ssh_alias":"studio-host","state":"active","tailnet_ip":"198.51.100.11"},"candidates":[]}`
	hostDoc   = `{"schema":"fleet.hosts.v1","hosts":[{"hid":"node-1-canon","state":"draining","state_reason":"x","state_since":"2026-11-13T19:00:00Z"}]}`
	placeBody = `{"schema":"fleet.placement.v1","placement_id":"01PL","kind":"job","state":"RUNNING","hid":"node-1-canon","request":{"classes":{"cpu":"std+"}},"created_at":"2026-11-13T19:00:00Z","started_at":null}`
)

func baseRoutes() map[string]spec {
	return map[string]spec{
		"GET /v1/fleet":                       {200, fleetBody},
		"GET /v1/halt":                        {200, haltBody},
		"GET /v1/sessions":                    {200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[],"sessions":[]}`},
		"GET /v1/advise":                      {200, `{"limits":{"provider":"codex"},"pick":"node-1","rows":[{"hid":"node-1","verdict":"eligible","reasons":[],"load":{"per_cpu":0.4},"providers":{"codex":{"state":"ok"}}}]}`},
		"GET /v1/resolve":                     {200, resolveAg},
		"POST /v1/hosts/node-1-canon/drain":   {200, hostDoc},
		"POST /v1/hosts/node-1-canon/undrain": {200, hostDoc},
		"GET /v1/placements":                  {200, `{"placements":[` + placeBody + `]}`},
		"GET /v1/placements/01PL":             {200, placeBody},
		"POST /v1/placements/01PL/stop":       {202, placeBody},
		"DELETE /v1/placements/01PL":          {200, placeBody},
		"POST /v1/run":                        {200, placeBody},
		"POST /v1/halt":                       {200, `{"halted":true,"reason":"r","remaining_s":60,"placements_refused":true}`},
		"DELETE /v1/halt":                     {200, haltBody},
	}
}

func jsonEq(t *testing.T, got, want string) {
	t.Helper()
	if want == "" {
		if strings.TrimSpace(got) != "" {
			t.Fatalf("body = %q, want none", got)
		}
		return
	}
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("body %q is not JSON: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("body = %s, want %s", got, want)
	}
}

func TestVerbsHitTheRightRoute(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []hit
	}{
		{"fleet default", nil, []hit{{"GET", "/v1/fleet", "", ""}, {"GET", "/v1/halt", "", ""}}},
		{"fleet explicit", []string{"fleet"}, []hit{{"GET", "/v1/fleet", "", ""}, {"GET", "/v1/halt", "", ""}}},
		{"sessions", []string{"sessions"}, []hit{{"GET", "/v1/sessions", "", ""}}},
		{
			"sessions host resolves",
			[]string{"sessions", "--host", "node-1"},
			[]hit{{"GET", "/v1/resolve", "name=node-1", ""}, {"GET", "/v1/sessions", "hid=node-1-canon", ""}},
		},
		{
			"advise",
			[]string{"advise", "--provider", "codex", "--verified", "--max-sessions", "3"},
			[]hit{{"GET", "/v1/advise", "max_sessions=3&provider=codex&verified=1", ""}},
		},
		{
			"advise prefer-known",
			[]string{"advise", "--provider", "codex", "--prefer-known"},
			[]hit{{"GET", "/v1/advise", "prefer_known=1&provider=codex", ""}},
		},
		{"resolve", []string{"resolve", "node-1"}, []hit{{"GET", "/v1/resolve", "name=node-1", ""}}},
		{
			"drain",
			[]string{"drain", "node-1", "--reason", "x"},
			[]hit{{"GET", "/v1/resolve", "name=node-1", ""}, {"POST", "/v1/hosts/node-1-canon/drain", "", `{"reason":"x"}`}},
		},
		{
			"drain no-notify flag after positional",
			[]string{"drain", "node-1", "--no-notify", "--reason", "y"},
			[]hit{{"GET", "/v1/resolve", "name=node-1", ""}, {"POST", "/v1/hosts/node-1-canon/drain", "", `{"reason":"y","notify":false}`}},
		},
		{
			"undrain",
			[]string{"undrain", "node-1"},
			[]hit{{"GET", "/v1/resolve", "name=node-1", ""}, {"POST", "/v1/hosts/node-1-canon/undrain", "", ""}},
		},
		{"placements", []string{"placements", "--state", "QUEUED,RUNNING"}, []hit{{"GET", "/v1/placements", "state=QUEUED%2CRUNNING", ""}}},
		{"placement", []string{"placement", "01PL"}, []hit{{"GET", "/v1/placements/01PL", "", ""}}},
		{
			"stop",
			[]string{"stop", "01PL", "--grace-s", "30", "--reason", "r"},
			[]hit{{"POST", "/v1/placements/01PL/stop", "", `{"grace_s":30,"reason":"r"}`}},
		},
		{"stop defaults", []string{"stop", "01PL"}, []hit{{"POST", "/v1/placements/01PL/stop", "", `{}`}}},
		{"cancel", []string{"cancel", "01PL"}, []hit{{"DELETE", "/v1/placements/01PL", "", ""}}},
		{
			"run",
			[]string{"run", "--kind", "job", "--classes", "cpu=std+,host=alwayson", "--holder", "h", "--max-wait-s", "30", "--dry-run", "--", "sleep", "1"},
			[]hit{{"POST", "/v1/run", "", `{"schema":"fleet.run.v1","kind":"job","classes":{"cpu":"std+","host":"alwayson"},"cmd":["sleep","1"],"holder":"h","max_wait_s":30,"dry_run":true}`}},
		},
		{
			"run with scope",
			[]string{"run", "--kind", "job", "--classes", "cpu=std+", "--holder", "h", "--scope", " /r/a, ,/r/b/c.go ", "--", "true"},
			[]hit{{"POST", "/v1/run", "", `{"schema":"fleet.run.v1","kind":"job","classes":{"cpu":"std+"},"cmd":["true"],"holder":"h","scope":["/r/a","/r/b/c.go"]}`}},
		},
		{
			"run with max runtime",
			[]string{"run", "--kind", "job", "--classes", "cpu=std+", "--holder", "h", "--max-runtime", "15m", "--", "true"},
			[]hit{{"POST", "/v1/run", "", `{"schema":"fleet.run.v1","kind":"job","classes":{"cpu":"std+"},"cmd":["true"],"holder":"h","max_runtime_s":900}`}},
		},
		{"halt read", []string{"halt"}, []hit{{"GET", "/v1/halt", "", ""}}},
		{"halt raise", []string{"halt", "--ttl-s", "60", "--reason", "r"}, []hit{{"POST", "/v1/halt", "", `{"reason":"r","ttl_s":60}`}}},
		{"halt clear", []string{"halt", "--clear"}, []hit{{"DELETE", "/v1/halt", "", ""}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, baseRoutes())
			code, _, errOut := execCLI(t, f.srv.URL, nil, tc.args...)
			if code != 0 {
				t.Fatalf("exit %d, stderr %q", code, errOut)
			}
			if len(f.hits) != len(tc.want) {
				t.Fatalf("hits = %+v, want %d requests", f.hits, len(tc.want))
			}
			for i, w := range tc.want {
				g := f.hits[i]
				if g.method != w.method || g.path != w.path || g.query != w.query {
					t.Fatalf("hit %d = %s %s?%s, want %s %s?%s", i, g.method, g.path, g.query, w.method, w.path, w.query)
				}
				jsonEq(t, g.body, w.body)
			}
		})
	}
}

func TestUsageErrorsExit64AndSendNothing(t *testing.T) {
	for _, args := range [][]string{
		{"bogus"},
		{"drain"},
		{"drain", "a", "b"},
		{"resolve"},
		{"placement"},
		{"stop"},
		{"cancel"},
		{"run", "--kind", "job", "--classes", "a=b"},                                           // no --
		{"run", "--kind", "x", "--classes", "a=b", "--", "true"},                               // bad kind
		{"run", "--kind", "job", "--", "true"},                                                 // no classes or profile
		{"run", "--kind", "job", "--classes", "nokv", "--", "true"},                            // bad class
		{"run", "--kind", "job", "--classes", "a=b", "--max-runtime", "30s", "--", "true"},     // under 1m
		{"run", "--kind", "job", "--classes", "a=b", "--max-runtime", "90500ms", "--", "true"}, // not whole seconds
		{"halt", "--ttl-s", "60"},
		{"halt", "--clear", "--reason", "x"},
		{"halt", "--dry-run-local"},
		{"--nope"},
		{"fleet", "extra"},
	} {
		f := newFake(t, baseRoutes())
		if code, _, _ := execCLI(t, f.srv.URL, nil, args...); code != 64 {
			t.Errorf("%v: exit %d, want 64", args, code)
		}
		if n := f.count(); n != 0 {
			t.Errorf("%v: %d requests sent on a usage error", args, n)
		}
	}
}

func TestControllerErrorIsExit1WithText(t *testing.T) {
	routes := baseRoutes()
	routes["POST /v1/run"] = spec{409, `{"schema":"fleet.placement.v1","state":"FAILED","reason":"no eligible host"}`}
	routes["GET /v1/placements/01PL"] = spec{404, `{"error":"not found"}`}
	routes["GET /v1/advise"] = spec{400, `plain text, not json`}
	f := newFake(t, routes)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"placement", "01PL"}, "404"},
		{[]string{"placement", "01PL"}, "not found"},
		{[]string{"run", "--kind", "job", "--classes", "a=b", "--", "true"}, "no eligible host"},
		{[]string{"advise"}, "plain text"},
	} {
		code, out, errOut := execCLI(t, f.srv.URL, nil, tc.args...)
		if code != 1 || !strings.Contains(errOut, tc.want) || out != "" {
			t.Errorf("%v: exit %d out %q err %q, want exit 1 and %q on stderr", tc.args, code, out, errOut, tc.want)
		}
	}
}

func TestTransportAndNonJSONAreExit2(t *testing.T) {
	f := newFake(t, baseRoutes())
	url := f.srv.URL
	f.srv.Close() // connection refused
	if code, out, errOut := execCLI(t, url, nil, "fleet"); code != 2 || out != "" || !strings.Contains(errOut, "UNKNOWN") {
		t.Errorf("refused: exit %d out %q err %q", code, out, errOut)
	}

	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, "<html>not json</html>"}
	routes["GET /v1/resolve"] = spec{200, `"a string, not an object"`}
	f2 := newFake(t, routes)
	if code, out, errOut := execCLI(t, f2.srv.URL, nil, "fleet"); code != 2 || out != "" || !strings.Contains(errOut, "not JSON") {
		t.Errorf("non-JSON 200: exit %d out %q err %q", code, out, errOut)
	}
	if code, _, _ := execCLI(t, f2.srv.URL, nil, "resolve", "node-1"); code != 2 {
		t.Errorf("wrong-shape 200: exit %d, want 2", code)
	}
	// the same non-JSON body under --json must not be passed through as ok
	if code, out, _ := execCLI(t, f2.srv.URL, nil, "--json", "fleet"); code != 2 || out != "" {
		t.Errorf("--json non-JSON: exit %d out %q", code, out)
	}
}

func TestUnknownRendersQuestionMarkNeverZero(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[
	  {"hid":"h1","state":"unverified","load":null,"seats":null,"sessions":{"count":null,"stale":true},"providers":null},
	  {"hid":"h2","state":"active","verified":true,"load":{"load1":3.5,"nproc":8,"cpu_some_avg10":null,"fresh":true},"seats":{"total":4,"free":2},"sessions":{"count":0,"stale":false},"providers":{"claude":{"state":"ok"},"codex":{}},"freshness":"FRESH","heartbeat_at":"2026-11-13T18:59:00Z"}]}`}
	routes["GET /v1/halt"] = spec{500, `{"error":"boom"}`}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "fleet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	lines := map[string][]string{}
	for _, l := range strings.Split(out, "\n") {
		if fs := strings.Fields(l); len(fs) > 0 {
			lines[fs[0]] = fs
		}
	}
	if want := []string{"h1", "unverified", "?", "?", "?", "?/?", "?", "?", "?", "?", "?", "?"}; !reflect.DeepEqual(lines["h1"], want) {
		t.Errorf("h1 row = %q, want %q", lines["h1"], want)
	}
	if want := []string{"h2", "active", "yes", "3.50/8", "?", "2/4", "0", "?", "?", "?", "claude:ok", "codex:?", "1m0s"}; !reflect.DeepEqual(lines["h2"], want) {
		t.Errorf("h2 row = %q, want %q", lines["h2"], want)
	}
	// counts block absent entirely: every cell is "?"
	if got := countsFields(out); !reflect.DeepEqual(got, strings.Split("? ? ? ? ? ? ? ? ?", " ")) {
		t.Errorf("counts row = %q, want all ?", got)
	}
	if !strings.Contains(out, "halt: ? (") || !strings.Contains(out, "advise pick: ?") {
		t.Errorf("halt failure and absent pick must print ?:\n%s", out)
	}
}

// countsFields returns the cells of the row under the HOSTS header.
func countsFields(out string) []string {
	ls := strings.Split(out, "\n")
	for i, l := range ls {
		if strings.HasPrefix(l, "HOSTS") && i+1 < len(ls) {
			return strings.Fields(ls[i+1])
		}
	}
	return nil
}

func TestFleetTableValues(t *testing.T) {
	f := newFake(t, baseRoutes())
	_, out, _ := execCLI(t, f.srv.URL, nil, "fleet")
	if got := countsFields(out); !reflect.DeepEqual(got, strings.Split("1 1 0 0 3 0 2 1 0", " ")) {
		t.Errorf("counts row = %q", got)
	}
	for _, want := range []string{"3.50/8", "12.3", "3/4", "claude:ok codex:walled", "30s", "halt: clear", "advise pick: node-1"} {
		if !strings.Contains(out, want) {
			t.Errorf("fleet output lacks %q:\n%s", want, out)
		}
	}
}

func TestJSONPassesBodyThrough(t *testing.T) {
	f := newFake(t, baseRoutes())
	code, out, _ := execCLI(t, f.srv.URL, nil, "--json", "fleet")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	jsonEq(t, out, fleetBody)
	if !strings.Contains(out, "\n  \"schema\"") {
		t.Errorf("not pretty-printed: %q", out)
	}
	if f.count() != 1 {
		t.Errorf("--json fleet made %d requests, want 1 (no halt call)", f.count())
	}
	// the flag also works after the verb
	code, out, _ = execCLI(t, f.srv.URL, nil, "placement", "01PL", "--json")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	jsonEq(t, out, placeBody)
	// a 409 run with --json keeps the body on stdout and still exits 1
	routes := baseRoutes()
	routes["POST /v1/run"] = spec{409, `{"state":"FAILED","reason":"no eligible host","decision":{"candidates":[]}}`}
	f2 := newFake(t, routes)
	code, out, errOut := execCLI(t, f2.srv.URL, nil, "--json", "run", "--kind", "job", "--classes", "a=b", "--", "true")
	if code != 1 || !strings.Contains(out, "decision") || !strings.Contains(errOut, "409") {
		t.Errorf("409 with --json: exit %d out %q err %q", code, out, errOut)
	}
}

func TestDryRunLocalSendsNothing(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"drain", "node-3", "--reason", "x", "--dry-run-local"}, []string{"POST ", "/v1/hosts/node-3/drain", `"reason": "x"`}},
		{[]string{"undrain", "node-3", "--dry-run-local"}, []string{"POST ", "/v1/hosts/node-3/undrain"}},
		{[]string{"stop", "01PL", "--dry-run-local"}, []string{"POST ", "/v1/placements/01PL/stop"}},
		{[]string{"cancel", "01PL", "--dry-run-local"}, []string{"DELETE ", "/v1/placements/01PL"}},
		{[]string{"run", "--kind", "job", "--classes", "a=b", "--dry-run-local", "--", "true"}, []string{"POST ", "/v1/run", `"fleet.run.v1"`}},
		{[]string{"halt", "--ttl-s", "60", "--reason", "r", "--dry-run-local"}, []string{"POST ", "/v1/halt", `"ttl_s": 60`}},
		{[]string{"halt", "--clear", "--dry-run-local"}, []string{"DELETE ", "/v1/halt"}},
	}
	for _, tc := range cases {
		f := newFake(t, baseRoutes())
		code, out, errOut := execCLI(t, f.srv.URL, nil, tc.args...)
		if code != 0 {
			t.Errorf("%v: exit %d %s", tc.args, code, errOut)
		}
		if n := f.count(); n != 0 {
			t.Errorf("%v: %d requests were sent", tc.args, n)
		}
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("%v: output lacks %q:\n%s", tc.args, w, out)
			}
		}
		if !strings.Contains(out, f.srv.URL) {
			t.Errorf("%v: output lacks the URL", tc.args)
		}
	}
}

func TestDrainResolvesBeforePostingAndStopsOnNoMatch(t *testing.T) {
	f := newFake(t, baseRoutes())
	if code, _, _ := execCLI(t, f.srv.URL, nil, "drain", "node-1", "--reason", "x"); code != 0 {
		t.Fatal("drain failed")
	}
	if len(f.hits) != 2 || f.hits[0].path != "/v1/resolve" || f.hits[1].path != "/v1/hosts/node-1-canon/drain" {
		t.Fatalf("hits = %+v: want resolve, then a POST to the canonical id", f.hits)
	}
	for _, match := range []string{"none", "ambiguous"} {
		routes := baseRoutes()
		routes["GET /v1/resolve"] = spec{200, `{"match":"` + match + `","host":null,"candidates":["a","b"]}`}
		f := newFake(t, routes)
		code, _, errOut := execCLI(t, f.srv.URL, nil, "drain", "node-9", "--reason", "x")
		if code != 1 || f.count() != 1 {
			t.Errorf("%s: exit %d with %d requests (%s); must stop after the resolve", match, code, f.count(), errOut)
		}
	}
}

func TestEnvAndFlagPrecedence(t *testing.T) {
	f := newFake(t, baseRoutes())
	other := newFake(t, baseRoutes())
	if code, _, _ := execCLI(t, "", map[string]string{"FLEET_CONTROLLER_URL": f.srv.URL}, "resolve", "node-1"); code != 0 || f.count() != 1 {
		t.Errorf("env URL not used: exit %d hits %d", code, f.count())
	}
	if code, _, _ := execCLI(t, other.srv.URL, map[string]string{"FLEET_CONTROLLER_URL": f.srv.URL}, "resolve", "node-1"); code != 0 || other.count() != 1 || f.count() != 1 {
		t.Errorf("--url must beat the env: exit %d hits %d/%d", code, other.count(), f.count())
	}
}

func TestSessionsAndAdviseRender(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/sessions"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[{"hid":"laptop-1","stale":true}],"sessions":[
	 {"hid":"node-1","session_id":"s-1","name":"worker","tool":"claude","cwd":"/var/lib/fleet/workspace/some/very/long/path/to/a/worktree","stale":false,"observed_at":"2026-11-13T18:59:50Z","attach":"ssh -t node-1 tmux attach -t x"},
	 {"hid":"node-1","session_id":"s-2","tool":"codex","stale":true,"observed_at":null,"attach":null}]}`}
	f := newFake(t, routes)
	dir := t.TempDir()
	code, out, errOut := execCLI(t, f.srv.URL, map[string]string{envAutonextDir: dir}, "sessions")
	if code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	for _, want := range []string{"worker", "10s", "ssh -t node-1 tmux attach -t x", "…", "s-2", "? (stale)", "no live session list", "laptop-1"} {
		if !strings.Contains(out, want) {
			t.Errorf("sessions output lacks %q:\n%s", want, out)
		}
	}
	code, out, _ = execCLI(t, f.srv.URL, nil, "advise", "--provider", "codex")
	if code != 0 || !strings.Contains(out, "pick: node-1") || !strings.Contains(out, "CODEX") || !strings.Contains(out, "eligible") {
		t.Errorf("advise output: exit %d\n%s", code, out)
	}
}

func TestResolveExitsNonZeroUnlessOneMatch(t *testing.T) {
	for _, tc := range []struct {
		match string
		want  int
	}{{"one", 0}, {"none", 1}, {"many", 1}} {
		routes := baseRoutes()
		routes["GET /v1/resolve"] = spec{200, `{"schema":"fleet.resolve.v1","name":"x","match":"` + tc.match + `","matched_on":null,"host":null,"candidates":[]}`}
		f := newFake(t, routes)
		code, out, errOut := execCLI(t, f.srv.URL, nil, "resolve", "x")
		if code != tc.want {
			t.Errorf("match %s: exit %d, want %d (%s)", tc.match, code, tc.want, errOut)
		}
		if !strings.Contains(out, "match:      "+tc.match) {
			t.Errorf("match %s: table not printed:\n%s", tc.match, out)
		}
	}
}

func TestSeatsUnknownWithoutHeartbeat(t *testing.T) {
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[
	  {"hid":"never1","state":"unverified","seats":{"total":0,"leased":0,"free":0}},
	  {"hid":"seen1","state":"unverified","seats":{"total":0,"leased":0,"free":0},"heartbeat_at":"2026-11-13T18:59:00Z"}]}`}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "fleet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	rows := map[string][]string{}
	for _, l := range strings.Split(out, "\n") {
		if fs := strings.Fields(l); len(fs) > 0 {
			rows[fs[0]] = fs
		}
	}
	if !strings.Contains(strings.Join(rows["never1"], " "), "?/?") {
		t.Errorf("never-heartbeat host must show seats ?/?: %q", rows["never1"])
	}
	if strings.Contains(strings.Join(rows["never1"], " "), "0/0") {
		t.Errorf("never-heartbeat host printed 0/0: %q", rows["never1"])
	}
	if !strings.Contains(strings.Join(rows["seen1"], " "), "0/0") {
		t.Errorf("a host with a heartbeat keeps its real 0/0: %q", rows["seen1"])
	}
}

// TestFleetExcludedRows: an excluded host that never heartbeat is expected
// silence and says why; one that heartbeats keeps its real age; an older
// controller (no excluded_code) keeps today's output; --json passes through.
func TestFleetExcludedRows(t *testing.T) {
	body := `{"generated_at":"2026-11-13T19:00:00Z","hosts":[
	  {"hid":"fenced-host-1","state":"unverified","excluded":true,"excluded_code":"third-party-shared","freshness":"NEVER","seats":{"total":0,"leased":0,"free":0}},
	  {"hid":"old-ctl","state":"unverified","excluded":true,"freshness":"NEVER","seats":{"total":0,"leased":0,"free":0}},
	  {"hid":"beating","state":"active","excluded":true,"excluded_code":"compiled-in","freshness":"FRESH","heartbeat_at":"2026-11-13T18:59:30Z","seats":{"total":2,"leased":0,"free":2}},
	  {"hid":"plain-never","state":"unverified","excluded":false,"freshness":"NEVER","seats":{"total":0,"leased":0,"free":0}},
	  {"hid":"unverified-code","state":"unverified","excluded":false,"excluded_code":"third-party-shared","freshness":"NEVER","seats":{"total":0,"leased":0,"free":0}}]}`
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, body}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "fleet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	line := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if fs := strings.Fields(l); len(fs) > 0 {
			line[fs[0]] = l
		}
	}
	for _, tc := range []struct {
		hid     string
		must    []string
		mustNot []string
	}{
		{"fenced-host-1", []string{"excluded (third-party-shared)", "n/a (excluded)"}, []string{"unverified", "never"}},
		{"old-ctl", []string{"unverified (excluded)", "never"}, []string{"n/a", "excluded ("}},
		{"beating", []string{"active (excluded)", "30s"}, []string{"n/a", "excluded (compiled-in)"}},
		{"plain-never", []string{"unverified", "never"}, []string{"excluded", "n/a"}},
		{"unverified-code", []string{"unverified", "never"}, []string{"excluded", "n/a"}},
	} {
		l, ok := line[tc.hid]
		if !ok {
			t.Errorf("%s: no row in:\n%s", tc.hid, out)
			continue
		}
		for _, m := range tc.must {
			if !strings.Contains(l, m) {
				t.Errorf("%s: row %q lacks %q", tc.hid, l, m)
			}
		}
		for _, m := range tc.mustNot {
			if strings.Contains(l, m) {
				t.Errorf("%s: row %q must not contain %q", tc.hid, l, m)
			}
		}
	}
	// --json is the raw body, field included.
	code, jout, _ := execCLI(t, f.srv.URL, nil, "--json", "fleet")
	if code != 0 {
		t.Fatalf("json exit %d", code)
	}
	jsonEq(t, jout, body)
}

func TestFleetAssociateNoHeartbeatExpectedAndStudioNever(t *testing.T) {
	body := `{"generated_at":"2026-11-16T19:00:00Z","hosts":[
	  {"hid":"owner-dev-1","state":"unverified","excluded":true,"excluded_code":"third-party-shared","tier":"associate","heartbeat_status":"no-heartbeat-expected","freshness":"no-heartbeat-expected","liveness":"no-heartbeat-expected","seats":{"total":0,"leased":0,"free":0}},
	  {"hid":"studio-host-5","state":"unverified","excluded":false,"freshness":"NEVER","liveness":"NEVER","seats":{"total":0,"leased":0,"free":0}}]}`
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, body}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "fleet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	lines := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if fs := strings.Fields(l); len(fs) > 0 {
			lines[fs[0]] = l
		}
	}
	pLine := lines["owner-dev-1"]
	if !strings.Contains(pLine, "excluded (third-party-shared)") || !strings.Contains(pLine, "n/a (no-heartbeat-expected)") || strings.Contains(pLine, "never") {
		t.Fatalf("owner-dev-1 row = %q, want excluded (third-party-shared) and n/a (no-heartbeat-expected)", pLine)
	}
	sLine := lines["studio-host-5"]
	if !strings.Contains(sLine, "never") || strings.Contains(sLine, "no-heartbeat-expected") {
		t.Fatalf("studio row = %q, want never without no-heartbeat-expected", sLine)
	}
}

func TestFleetRendersComputeUnitHostView(t *testing.T) {
	body := `{"generated_at":"2026-11-17T21:00:00Z","hosts":[
	  {"hid":"node-1","state":"active","verified":true,"freshness":"FRESH","heartbeat_at":"2026-11-17T20:59:45Z","seats":{"total":8,"leased":2,"free":6},"compute_unit":{"schema":"fleet.compute-unit.v1","kvm_available":true,"cgroup_io_delegated":true,"compute_unit_tier":"tier1-kvm-firecracker","adot_collector_active":true}},
	  {"hid":"node-2","state":"active","verified":true,"freshness":"FRESH","heartbeat_at":"2026-11-17T20:59:50Z","seats":{"total":5,"leased":1,"free":4},"compute_unit":{"schema":"fleet.compute-unit.v1","kvm_available":false,"cgroup_io_delegated":true,"compute_unit_tier":"tier2-cgroup-v2-container"}},
	  {"hid":"node-3","state":"active","verified":true,"freshness":"FRESH","heartbeat_at":"2026-11-17T20:59:55Z","seats":{"total":2,"leased":0,"free":2}}]}`
	routes := baseRoutes()
	routes["GET /v1/fleet"] = spec{200, body}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "fleet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		"UNIT-HOST", "COMPUTE-TIER", "KVM", "CGROUP-IO", "ADOT",
		"tier1-kvm-firecracker",
		"tier2-cgroup-v2-container",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	foundNode2, foundNode3 := false, false
	inUnitSection := false
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "UNIT-HOST") {
			inUnitSection = true
			continue
		}
		if !inUnitSection {
			continue
		}
		fs := strings.Fields(l)
		if len(fs) == 5 && fs[0] == "node-2" {
			foundNode2 = true
			want := []string{"node-2", "tier2-cgroup-v2-container", "no", "yes", "?"}
			if !reflect.DeepEqual(fs, want) {
				t.Fatalf("node-2 compute-unit row = %q, want %q", fs, want)
			}
		}
		if len(fs) == 5 && fs[0] == "node-3" {
			foundNode3 = true
			want := []string{"node-3", "?", "?", "?", "?"}
			if !reflect.DeepEqual(fs, want) {
				t.Fatalf("node-3 compute-unit row = %q, want %q", fs, want)
			}
		}
	}
	if !foundNode2 || !foundNode3 {
		t.Fatalf("missing compute-unit rows in output:\n%s", out)
	}
}
