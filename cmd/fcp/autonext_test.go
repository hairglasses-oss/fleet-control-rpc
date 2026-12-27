package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func listing(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		out[e.Name()] = string(b)
	}
	return out
}

// t0 is 2026-11-13T19:00:00Z = 11:00 AM PST.
func fixtureDir(t *testing.T) string {
	dir := t.TempDir()
	// STALL: armed, window open, last tick 10 minutes ago
	write(t, dir, "aaaaaaaa-stall.json", `{"state":"armed","expires_at":"2026-11-13T22:00:00.000Z","last_tick_at":"2026-11-13T18:50:00.000Z"}`)
	// OK: holding, tick 1 minute ago, hold extended 10 minutes
	write(t, dir, "bbbbbbbb-ok.json", `{"state":"holding","expires_at":"2026-11-13T20:00:00.000Z","last_tick_at":"2026-11-13T18:59:00.000Z","hold_extended_ms":600000}`)
	// UNKNOWN: armed, window open, no last_tick_at key (the common record today)
	write(t, dir, "cccccccc-nolasttick.json", `{"state":"armed","expires_at":"2026-11-13T22:00:00.000Z","mod_version":"0.36.6"}`)
	// EXPIRED: window passed
	write(t, dir, "dddddddd-expired.json", `{"state":"expired","expires_at":"2026-11-13T18:00:00.000Z","last_tick_at":"2026-11-13T17:59:00.000Z"}`)
	// .tmp fallback: no .json at all
	write(t, dir, "eeeeeeee-tmponly.json.tmp", `{"state":"holding","expires_at":"2026-11-13T21:00:00.000Z","last_tick_at":"2026-11-13T18:59:30.000Z"}`)
	// .tmp fallback: .json is unparsable
	write(t, dir, "ffffffff-badjson.json", `{"state":"armed", this is not json`)
	write(t, dir, "ffffffff-badjson.json.tmp", `{"state":"armed","expires_at":"2026-11-13T21:00:00.000Z","last_tick_at":"2026-11-13T18:59:50.000Z"}`)
	// unparsable and no .tmp: UNKNOWN
	write(t, dir, "99999999-garbage.json", `not json at all`)
	return dir
}

func rowsByPrefix(t *testing.T, c *cli) map[string]autonextRow {
	t.Helper()
	v := c.readAutonext()
	if v.err != nil {
		t.Fatal(v.err)
	}
	out := map[string]autonextRow{}
	for _, r := range v.rows {
		out[r.SID[:8]] = r
	}
	return out
}

func testCLI(dir string) *cli {
	return &cli{autonextDir: dir, getenv: func(string) string { return "" }, now: func() time.Time { return t0 }}
}

func TestAutonextHealthTable(t *testing.T) {
	dir := fixtureDir(t)
	rows := rowsByPrefix(t, testCLI(dir))
	cases := []struct {
		prefix, health, tickAge, window, source string
	}{
		{"aaaaaaaa", "STALL", "10m0s", "armed until 2:00 PM PST", "json"},
		{"bbbbbbbb", "OK", "1m0s", "holding until 12:00 PM PST +10m hold", "json"},
		{"cccccccc", "UNKNOWN", "?", "armed until 2:00 PM PST", "json"},
		{"dddddddd", "EXPIRED", "1h1m0s", "expired until 10:00 AM PST", "json"},
		{"eeeeeeee", "OK", "30s", "holding until 1:00 PM PST", "tmp"},
		{"ffffffff", "OK", "10s", "armed until 1:00 PM PST", "tmp"},
		{"99999999", "UNKNOWN", "?", "?", "none"},
	}
	for _, tc := range cases {
		r, ok := rows[tc.prefix]
		if !ok {
			t.Errorf("%s: no row", tc.prefix)
			continue
		}
		if r.Health != tc.health || r.TickAge != tc.tickAge || r.Window != tc.window || r.Source != tc.source {
			t.Errorf("%s: got health=%s tick=%s window=%q source=%s; want %s %s %q %s",
				tc.prefix, r.Health, r.TickAge, r.Window, r.Source, tc.health, tc.tickAge, tc.window, tc.source)
		}
	}
}

func TestAutonextMissingLastTickIsNeverStallOrOK(t *testing.T) {
	now := t0
	for _, state := range []string{"armed", "holding", "other", ""} {
		rec := &autonextRecord{State: state, ExpiresAt: "2026-11-13T22:00:00Z"}
		if h := computeRow("s", rec, "json", now).Health; h != "UNKNOWN" {
			t.Errorf("state %q with no last_tick_at: health %s, want UNKNOWN", state, h)
		}
	}
	// the other direction: only armed/holding with an old tick is STALL
	old := "2026-11-13T18:00:00Z"
	for state, want := range map[string]string{"armed": "STALL", "holding": "STALL", "off": "OK", "other": "OK"} {
		rec := &autonextRecord{State: state, ExpiresAt: "2026-11-13T22:00:00Z", LastTickAt: old}
		if h := computeRow("s", rec, "json", now).Health; h != want {
			t.Errorf("state %q old tick: health %s, want %s", state, h, want)
		}
	}
	// 3m exactly is not over the limit; 3m1s is
	for tick, want := range map[string]string{"2026-11-13T18:57:00Z": "OK", "2026-11-13T18:56:59Z": "STALL"} {
		rec := &autonextRecord{State: "armed", ExpiresAt: "2026-11-13T22:00:00Z", LastTickAt: tick}
		if h := computeRow("s", rec, "json", now).Health; h != want {
			t.Errorf("tick %s: health %s, want %s", tick, h, want)
		}
	}
	// expiry wins over a stale tick; a boundary now == expires_at is expired
	rec := &autonextRecord{State: "armed", ExpiresAt: "2026-11-13T19:00:00Z", LastTickAt: old}
	if h := computeRow("s", rec, "json", now).Health; h != "EXPIRED" {
		t.Errorf("now == expires_at: health %s, want EXPIRED", h)
	}
	// an unreadable expiry cannot be called OK or STALL
	rec = &autonextRecord{State: "armed", LastTickAt: old}
	if h := computeRow("s", rec, "json", now).Health; h != "UNKNOWN" {
		t.Errorf("no expires_at: health %s, want UNKNOWN", h)
	}
}

func TestAutonextPacificFormatting(t *testing.T) {
	cases := []struct{ expires, want string }{
		{"2026-11-13T18:41:08.332Z", "holding until 10:41 AM PST"},
		{"2026-11-13T23:05:00Z", "holding until 3:05 PM PST"},
		{"2026-11-14T04:00:00Z", "holding until 8:00 PM PST"},
		{"2026-11-14T19:00:00Z", "holding until Nov 14 11:00 AM PST"}, // another Pacific day
	}
	for _, tc := range cases {
		r := computeRow("s", &autonextRecord{State: "holding", ExpiresAt: tc.expires, LastTickAt: "2026-11-13T18:59:00Z"}, "json", t0)
		if r.Window != tc.want {
			t.Errorf("%s: window %q, want %q", tc.expires, r.Window, tc.want)
		}
	}
	summer := time.Date(2026, 7, 1, 18, 0, 0, 0, time.UTC)
	r := computeRow("s", &autonextRecord{State: "armed", ExpiresAt: "2026-07-01T19:00:00Z", LastTickAt: "2026-07-01T17:59:00Z"}, "json", summer)
	if r.Window != "armed until 12:00 PM PDT" {
		t.Errorf("summer window %q", r.Window)
	}
}

func TestAutonextHoldSuffix(t *testing.T) {
	f := func(ms float64) *float64 { return &ms }
	for _, tc := range []struct {
		ms   *float64
		want string
	}{
		{nil, "holding until 12:00 PM PST"},
		{f(0), "holding until 12:00 PM PST"},
		{f(-5), "holding until 12:00 PM PST"},
		{f(1000), "holding until 12:00 PM PST +1m hold"},
		{f(1800000), "holding until 12:00 PM PST +30m hold"},
	} {
		r := computeRow("s", &autonextRecord{State: "holding", ExpiresAt: "2026-11-13T20:00:00Z", LastTickAt: "2026-11-13T18:59:00Z", HoldExtendedMs: tc.ms}, "json", t0)
		if r.Window != tc.want {
			t.Errorf("hold %v: window %q, want %q", tc.ms, r.Window, tc.want)
		}
	}
}

func TestAutonextCommandFiltersAndJSON(t *testing.T) {
	dir := fixtureDir(t)
	before := listing(t, dir)
	code, out, errOut := execCLI(t, "", map[string]string{envAutonextDir: dir}, "autonext")
	if code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if !strings.Contains(out, "THIS host only") || !strings.Contains(out, "TICK_AGE") {
		t.Errorf("header missing:\n%s", out)
	}
	if strings.Contains(out, "dddddddd") {
		t.Errorf("an expired row is shown without --all:\n%s", out)
	}
	for _, p := range []string{"aaaaaaaa", "bbbbbbbb", "cccccccc", "eeeeeeee", "ffffffff", "99999999"} {
		if !strings.Contains(out, p) {
			t.Errorf("row %s missing:\n%s", p, out)
		}
	}
	code, out, _ = execCLI(t, "", nil, "--autonext-dir", dir, "autonext", "--all")
	if code != 0 || !strings.Contains(out, "dddddddd") || !strings.Contains(out, "EXPIRED") {
		t.Errorf("--all: exit %d\n%s", code, out)
	}
	code, out, _ = execCLI(t, "", nil, "autonext", "--autonext-dir", dir, "--json")
	if code != 0 {
		t.Fatalf("--json exit %d", code)
	}
	var doc struct {
		HostLocal bool          `json:"host_local"`
		Rows      []autonextRow `json:"rows"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !doc.HostLocal || len(doc.Rows) != 6 {
		t.Fatalf("--json: err %v host_local %v rows %d\n%s", err, doc.HostLocal, len(doc.Rows), out)
	}
	for _, r := range doc.Rows {
		if r.SID == "cccccccc-nolasttick" && (r.Health != "UNKNOWN" || r.TickAgeS != nil) {
			t.Errorf("missing last_tick_at must be null tick_age_s and UNKNOWN: %+v", r)
		}
	}
	if after := listing(t, dir); !reflect.DeepEqual(before, after) {
		t.Error("the auto-next directory changed: the reader must never write, rename or remove")
	}
}

func TestAutonextUnreadableDirIsExit2(t *testing.T) {
	code, out, errOut := execCLI(t, "", nil, "autonext", "--autonext-dir", filepath.Join(t.TempDir(), "absent"))
	if code != 2 || out != "" || !strings.Contains(errOut, "UNKNOWN") {
		t.Errorf("exit %d out %q err %q", code, out, errOut)
	}
}

func TestAutonextDirPrecedence(t *testing.T) {
	flagDir, envDir := t.TempDir(), t.TempDir()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local/state/auto-next/all"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &cli{getenv: func(k string) string { return map[string]string{"HOME": home, envAutonextDir: envDir}[k] }}
	if got := c.resolveAutonextDir(); got != envDir {
		t.Errorf("env: %s", got)
	}
	c.autonextDir = flagDir
	if got := c.resolveAutonextDir(); got != flagDir {
		t.Errorf("flag: %s", got)
	}
	c = &cli{getenv: func(k string) string { return map[string]string{"HOME": home}[k] }}
	if got := c.resolveAutonextDir(); got != filepath.Join(home, ".local/state/auto-next/all") {
		t.Errorf("default: %s", got)
	}
}

func TestSessionsAutonextColumn(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "s-1.json", `{"state":"armed","expires_at":"2026-11-13T22:00:00Z","last_tick_at":"2026-11-13T18:50:00Z"}`)
	routes := baseRoutes()
	routes["GET /v1/sessions"] = spec{200, `{"generated_at":"2026-11-13T19:00:00Z","hosts":[],"sessions":[
	 {"hid":"node-1","session_id":"s-1","name":"has-file","tool":"claude","stale":false,"observed_at":"2026-11-13T18:59:50Z","attach":null},
	 {"hid":"node-1","session_id":"s-2","name":"no-file","tool":"claude","stale":false,"observed_at":"2026-11-13T18:59:50Z","attach":null}]}`}
	f := newFake(t, routes)
	code, out, errOut := execCLI(t, f.srv.URL, nil, "sessions", "--autonext-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	var withFile, withoutFile string
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.Contains(l, "has-file"):
			withFile = l
		case strings.Contains(l, "no-file"):
			withoutFile = l
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(withFile), "STALL") {
		t.Errorf("row with a local file lacks its health: %q", withFile)
	}
	if strings.Contains(withoutFile, "STALL") || strings.Contains(withoutFile, "OK") || strings.Contains(withoutFile, "UNKNOWN") {
		t.Errorf("row without a local file must be blank in the autonext column: %q", withoutFile)
	}
	if !strings.Contains(out, "AUTONEXT (this host only)") {
		t.Errorf("header must say host-local:\n%s", out)
	}
	// an unreadable directory leaves the column blank and the command ok
	code, out, _ = execCLI(t, f.srv.URL, nil, "sessions", "--autonext-dir", filepath.Join(dir, "absent"))
	if code != 0 || strings.Contains(out, "STALL") {
		t.Errorf("absent dir: exit %d\n%s", code, out)
	}
}
