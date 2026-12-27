package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

// TestHostAuthDenialsCountedAndLogged: every 403 from authHost counts once
// under its reason on /metrics, the reply text is unchanged, and the log line
// for one node, hid and reason is written once per authDenialLogEvery with the
// number of refusals it held back (a heartbeat refused repeatedly for hours with nothing on the controller side).
func TestHostAuthDenialsCountedAndLogged(t *testing.T) {
	r, _ := realStoreRig(t, &fakeLauncher{}) // /metrics needs the real store
	now := t0
	r.srv.Now = func() time.Time { return now }
	r.h = r.srv.Handler()
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", At: t0}

	mismatch := func() {
		t.Helper()
		w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode1, hb)
		want := `{"error":"node studio-host is not host node-2: name mismatch (host node-2 is registry name studio-host-2)"}`
		if w.Code != 403 || strings.TrimSpace(w.Body.String()) != want {
			t.Fatalf("mismatch post: %d %q", w.Code, w.Body.String())
		}
	}
	denialLines := func() []string {
		var out []string
		for _, l := range r.logs {
			if strings.HasPrefix(l, "host auth denied ") {
				out = append(out, l)
			}
		}
		return out
	}

	for i := 0; i < 3; i++ {
		mismatch()
		now = now.Add(30 * time.Second)
	}
	if got := denialLines(); len(got) != 1 ||
		got[0] != "host auth denied POST /v1/hosts/node-2/heartbeat: node studio-host is not host node-2: name mismatch (host node-2 is registry name studio-host-2)" {
		t.Fatalf("after three refusals in 90 s want one line, got %q", got)
	}
	if w := r.do("POST", "/v1/hosts/ghost/heartbeat", addrNode2, hb); w.Code != 403 {
		t.Fatalf("unknown hid: %d %s", w.Code, w.Body.String())
	}
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrMobile, hb); w.Code != 403 {
		t.Fatalf("untagged: %d %s", w.Code, w.Body.String())
	}
	if got := denialLines(); len(got) != 3 {
		t.Fatalf("each new node/hid/reason logs at once; want 3 lines, got %q", got)
	}

	// Past the throttle window the same refusal logs again, naming the two held back.
	now = t0.Add(authDenialLogEvery + time.Minute)
	mismatch()
	got := denialLines()
	if len(got) != 4 || !strings.HasSuffix(got[3], "(2 more since the last line)") {
		t.Fatalf("want a 4th line naming 2 held back, got %q", got)
	}
	// An accepted write is not a denial.
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 && w.Code != 204 {
		t.Fatalf("matching node: %d %s", w.Code, w.Body.String())
	}

	w := r.do("GET", "/metrics", addrNode2, nil)
	if w.Code != 200 {
		t.Fatalf("metrics %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"# TYPE fleet_host_auth_denials_total counter",
		`fleet_host_auth_denials_total{reason="name_mismatch"} 4`,
		`fleet_host_auth_denials_total{reason="unknown_hid"} 1`,
		`fleet_host_auth_denials_total{reason="untagged"} 1`,
		`fleet_host_auth_denials_total{reason="other"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "fleet_host_auth_denials_total{") && (strings.Contains(line, "ghost") || strings.Contains(line, "studio-host")) {
			t.Errorf("metrics leaked a node or hid label: %s", line)
		}
	}
}

// TestAuthDenialsVocabularyAndBound: an unknown reason counts as "other", and
// a flood of caller-chosen hids cannot grow the throttle past its cap.
func TestAuthDenialsVocabularyAndBound(t *testing.T) {
	var a authDenials
	if logNow, _ := a.add("bogus", "n", "h", t0); !logNow {
		t.Fatal("first refusal must log")
	}
	if got := a.snapshot(); got["other"] != 1 || got["bogus"] != 0 || len(got) != 1 {
		t.Fatalf("snapshot %v; want only other=1", got)
	}
	for i := 0; i < 3*authDenialLogKeys; i++ {
		a.add("unknown_hid", "n", fmt.Sprintf("ghost-%d", i), t0)
		if n := len(a.logged); n > authDenialLogKeys {
			t.Fatalf("throttle holds %d keys after %d hids; cap %d", n, i+1, authDenialLogKeys)
		}
	}
	if got := a.snapshot()["unknown_hid"]; got != int64(3*authDenialLogKeys) {
		t.Fatalf("unknown_hid %d; every refusal counts even when the throttle resets", got)
	}
}
