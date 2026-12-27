package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestSessionsFeedGolden pins the exact reply for the fixture: node-1 live with two
// rows, node-3 stale with one, node-8 stale and empty (still listed under hosts).
func TestSessionsFeedGolden(t *testing.T) {
	r := readFixture(t)
	w := r.do("GET", "/v1/sessions", addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("code %d %s", w.Code, w.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	delete(got, "note")
	want := `{
	"schema": "fleet.sessions.v1",
	"generated_at": "2026-11-08T01:30:00Z",
	"hosts_total": 3, "hosts_stale": 2, "sessions_total": 3, "sessions_live": 2,
	"hosts": [
		{"hid":"node-1","registry_name":"r-node-1","stale":false,"observed_at":"2026-11-08T01:29:52Z","sessions":2},
		{"hid":"node-3","registry_name":"r-node-3","stale":true,"observed_at":"2026-11-08T01:25:00Z","sessions":1},
		{"hid":"node-8","registry_name":"r-node-8","stale":true,"observed_at":null,"sessions":0}
	],
	"sessions": [
		{"hid":"node-1","registry_name":"r-node-1","session_id":"s-a","name":"api-worker","tool":"claude","cwd":"/data/work","tmux":"agent-x@agent-x:0.0","inbox":"uds","stale":false,"observed_at":"2026-11-08T01:29:52Z","attach":"ssh -t node-1-ssh tmux -L agent-x attach -t agent-x"},
		{"hid":"node-1","registry_name":"r-node-1","session_id":"s-b","name":"worker","tool":"codex","inbox":"none","stale":false,"observed_at":"2026-11-08T01:29:50Z","attach":null},
		{"hid":"node-3","registry_name":"r-node-3","session_id":"s-c","name":"old","tool":"claude","tmux":"main:1.0","inbox":"tmux","stale":true,"observed_at":"2026-11-08T01:25:00Z","attach":"ssh -t r-node-3 tmux attach -t main"}
	]
}`
	var wantM map[string]any
	if err := json.Unmarshal([]byte(want), &wantM); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, wantM) {
		g, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("reply differs from golden:\n%s", g)
	}
	if n, _ := json.Marshal(json.RawMessage(w.Body.Bytes())); !strings.Contains(string(n), "sessions_live") {
		t.Error("no sessions_live")
	}
}

// TestSessionsFeedStaleNeverLive: a stale host's rows stay in the feed, marked,
// and never reach sessions_live.
func TestSessionsFeedStaleNeverLive(t *testing.T) {
	r := readFixture(t)
	doc := getDoc(t, r, "/v1/sessions?hid=node-3", addrMobile, 200)
	if doc["sessions_total"] != 1.0 || doc["sessions_live"] != 0.0 || doc["hosts_stale"] != 1.0 {
		t.Errorf("node-3 only: %v", doc)
	}
	rows := doc["sessions"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["stale"] != true {
		t.Errorf("rows %v", rows)
	}
}

func feedIDs(doc map[string]any) []string {
	var out []string
	for _, row := range doc["sessions"].([]any) {
		out = append(out, row.(map[string]any)["session_id"].(string))
	}
	return out
}

func TestSessionsFeedFilters(t *testing.T) {
	cases := []struct {
		query     string
		ids       []string
		hosts     float64
		hostStale float64
		live      float64
	}{
		{"", []string{"s-a", "s-b", "s-c"}, 3, 2, 2},
		{"?hid=node-1", []string{"s-a", "s-b"}, 1, 0, 2},
		{"?tool=claude", []string{"s-a", "s-c"}, 3, 2, 1},
		{"?tool=CODEX", []string{"s-b"}, 3, 2, 1},
		{"?stale=1", []string{"s-c"}, 2, 2, 0},
		{"?stale=0", []string{"s-a", "s-b"}, 1, 0, 2},
		{"?hid=node-1&tool=claude&stale=0", []string{"s-a"}, 1, 0, 1},
		{"?hid=node-1&stale=1", nil, 0, 0, 0},
		{"?hid=nope", nil, 0, 0, 0},
		{"?tool=gemini", nil, 3, 2, 0},
	}
	for _, c := range cases {
		r := readFixture(t)
		doc := getDoc(t, r, "/v1/sessions"+c.query, addrMobile, 200)
		if got := feedIDs(doc); !reflect.DeepEqual(got, c.ids) {
			t.Errorf("%q: sessions %v, want %v", c.query, got, c.ids)
		}
		if doc["hosts_total"] != c.hosts || doc["hosts_stale"] != c.hostStale || doc["sessions_live"] != c.live || doc["sessions_total"] != float64(len(c.ids)) {
			t.Errorf("%q: totals hosts %v stale %v live %v total %v, want %v %v %v %d",
				c.query, doc["hosts_total"], doc["hosts_stale"], doc["sessions_live"], doc["sessions_total"], c.hosts, c.hostStale, c.live, len(c.ids))
		}
	}
}

func TestSessionsFeedBadParameters(t *testing.T) {
	for _, q := range []string{"?x=1", "?stale=2", "?stale=true", "?stale=", "?hid=", "?tool=", "?hid=node-1&hid=node-3", "?name=node-1"} {
		r := readFixture(t)
		doc := getDoc(t, r, "/v1/sessions"+q, addrMobile, http.StatusBadRequest)
		if e, _ := doc["error"].(string); e == "" {
			t.Errorf("%q: no error text: %v", q, doc)
		}
	}
}

func TestSessionsFeedEmptyFleet(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	doc := getDoc(t, r, "/v1/sessions", addrMobile, 200)
	if doc["hosts"] == nil || doc["sessions"] == nil || doc["sessions_total"] != 0.0 || doc["hosts_total"] != 0.0 {
		t.Errorf("empty fleet: %v", doc)
	}
}

func TestAttachLine(t *testing.T) {
	cases := []struct {
		alias string
		tmux  string
		want  string // "" = nil
	}{
		{"node-1", "agent-x@agent-x:0.0", "ssh -t node-1 tmux -L agent-x attach -t agent-x"},
		{"node-1", "main:1.0", "ssh -t node-1 tmux attach -t main"},
		{"node-1", "solo", "ssh -t node-1 tmux attach -t solo"},
		{"node-1", "my sess:0.0", "ssh -t node-1 tmux attach -t 'my sess'"},
		{"node-1", "", ""},
		{"", "main:1.0", ""},
	}
	for _, c := range cases {
		got := attachLine(c.alias, model.Session{Tmux: c.tmux})
		switch {
		case c.want == "" && got != nil:
			t.Errorf("%q %q: %q, want nil", c.alias, c.tmux, *got)
		case c.want != "" && (got == nil || *got != c.want):
			t.Errorf("%q %q: %v, want %q", c.alias, c.tmux, got, c.want)
		}
	}
}

// TestSessionsFeedAliasFallback: the ssh name is ssh_alias, else registry_name.
func TestSessionsFeedAliasFallback(t *testing.T) {
	r := readFixture(t)
	doc := getDoc(t, r, "/v1/sessions?hid=node-3", addrMobile, 200)
	att := doc["sessions"].([]any)[0].(map[string]any)["attach"]
	if att != "ssh -t r-node-3 tmux attach -t main" {
		t.Errorf("attach %v", att)
	}
}
