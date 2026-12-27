package api

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const (
	gsA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	gsB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// gsStore adds the optional GitSyncReader to the fake store.
type gsStore struct {
	*fakeStore
	facts map[string]map[string]string
	at    map[string]time.Time
}

func (g *gsStore) GitSyncFacts(_ context.Context, hid string) (map[string]string, time.Time, bool, error) {
	f, ok := g.facts[hid]
	return f, g.at[hid], ok, nil
}

// gsRow builds one gitsync.checkout.<i> value; kv overrides the defaults of a
// healthy, current checkout.
func gsRow(kv ...string) string {
	m := map[string]string{
		"name": "claude-tools", "state": "ok", "reason": "-", "head": gsA, "origin_main": gsA,
		"behind": "0", "ahead": "0", "branch": "main", "dirty": "0", "origin_main_age_s": "60",
		"observed_at": "2026-11-08T01:29:30Z", "fetch": "ok", "remote_main": gsA,
		"fetch_timeout_s": "15", "fetch_elapsed_ms": "300", "fetch_at": "2026-11-08T01:29:00Z",
	}
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == "\x00" {
			delete(m, kv[i])
		} else {
			m[kv[i]] = kv[i+1]
		}
	}
	var b []string
	for k, v := range m {
		b = append(b, k+"="+v)
	}
	return strings.Join(b, " ")
}

func gsFacts(rows ...string) map[string]string {
	f := map[string]string{"gitsync.state": "observed", "gitsync.count": strconv.Itoa(len(rows)), "gitsync.agent_build": "abc123"}
	for i, r := range rows {
		f["gitsync.checkout."+strconv.Itoa(i)] = r
	}
	return f
}

func TestGitSyncSyncAndStaleTable(t *testing.T) {
	cases := []struct {
		name  string
		row   string
		sync  string
		stale bool
	}{
		{"current", gsRow(), "current", false},
		{"current is never stale, however old origin/main", gsRow("origin_main_age_s", "99999"), "current", false},
		{"behind", gsRow("behind", "4", "origin_main_age_s", "60"), "behind", false},
		{"behind at exactly 2h is not stale", gsRow("behind", "4", "origin_main_age_s", "7200"), "behind", false},
		{"behind past 2h is stale", gsRow("behind", "4", "origin_main_age_s", "7201"), "behind", true},
		{"remote ahead of local origin/main with behind 0", gsRow("remote_main", gsB, "origin_main_age_s", "9000"), "remote-ahead", true},
		{"fetch hang", gsRow("fetch", "fetch-auth-hang", "remote_main", "-", "reason", "timeout"), "fetch-failed", false},
		{"fetch hang, old origin/main", gsRow("fetch", "fetch-auth-hang", "remote_main", "-", "origin_main_age_s", "20000"), "fetch-failed", true},
		{"fetch auth failed", gsRow("fetch", "fetch-auth-failed", "remote_main", "-"), "fetch-failed", false},
		{"network down", gsRow("fetch", "network-down", "remote_main", "-"), "fetch-failed", false},
		{"fetch error", gsRow("fetch", "error", "remote_main", "-"), "fetch-failed", false},
		{"fetch failed outranks behind", gsRow("fetch", "fetch-auth-hang", "remote_main", "-", "behind", "4"), "fetch-failed", false},
		{"pending is unknown", gsRow("fetch", "pending", "remote_main", "-", "fetch_at", "-", "fetch_timeout_s", "-", "fetch_elapsed_ms", "-"), "unknown", false},
		{"unreadable behind is unknown, never current", gsRow("behind", "-", "ahead", "-"), "unknown", false},
		{"unreadable behind with old origin/main is stale", gsRow("behind", "-", "origin_main_age_s", "8000"), "unknown", true},
		{"no origin/main ref is unknown", gsRow("origin_main", "-", "behind", "-", "ahead", "-", "origin_main_age_s", "-"), "unknown", false},
		{"unknown verdict string", gsRow("fetch", "whatever"), "unknown", false},
		{"absent", gsRow("state", "absent", "reason", "path_missing", "head", "-", "origin_main", "-", "behind", "-", "ahead", "-", "branch", "-", "dirty", "-", "origin_main_age_s", "-", "fetch", "-", "remote_main", "-", "fetch_timeout_s", "-", "fetch_elapsed_ms", "-", "fetch_at", "-"), "unknown", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := gitSyncOf(gsFacts(tc.row), t0.Add(-time.Minute), true, t0)
			if v.State != "observed" || len(v.Checkouts) != 1 {
				t.Fatalf("block: %+v", v)
			}
			c := v.Checkouts[0]
			if c.Sync != tc.sync || c.Stale != tc.stale {
				t.Fatalf("sync=%s stale=%v, want %s %v (%+v)", c.Sync, c.Stale, tc.sync, tc.stale, c)
			}
		})
	}
}

func TestGitSyncRowJSONNullsAreNotZeros(t *testing.T) {
	row := gsRow("behind", "-", "ahead", "-", "dirty", "-", "head", "-", "branch", "-", "origin_main_age_s", "-",
		"fetch", "fetch-auth-hang", "remote_main", "-", "reason", "timeout")
	v := gitSyncOf(gsFacts(row), t0.Add(-time.Minute), true, t0)
	b, err := json.Marshal(v.Checkouts[0])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"name":"claude-tools","state":"ok","head":null,"origin_main":"` + gsA + `","behind":null,"ahead":null,"branch":null,"dirty":null,` +
		`"origin_main_age_s":null,"observed_at":"2026-11-08T01:29:30Z","fetch_probe":{"verdict":"fetch-auth-hang","remote_main":null,"reason":"timeout","timeout_s":15,"elapsed_ms":300,"observed_at":"2026-11-08T01:29:00Z"},` +
		`"sync":"fetch-failed","stale":false}`
	// On an ok row the row's reason is the fetch reason and sits in fetch_probe.
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

func TestGitSyncBlockStates(t *testing.T) {
	fresh := t0.Add(-time.Minute)
	edge := t0.Add(-model.LabelsFreshFor)
	old := t0.Add(-model.LabelsFreshFor - time.Second)
	row := gsRow()
	t.Run("never reported", func(t *testing.T) {
		v := gitSyncOf(nil, time.Time{}, false, t0)
		if v.State != "absent" || v.Checkouts != nil || v.ObservedAt != nil || v.Stale {
			t.Fatalf("%+v", v)
		}
		b, _ := json.Marshal(v)
		if strings.Contains(string(b), `"checkouts":[`) || !strings.Contains(string(b), `"checkouts":null`) {
			t.Fatalf("absent must carry null checkouts, never an empty list: %s", b)
		}
	})
	t.Run("error with reason", func(t *testing.T) {
		v := gitSyncOf(map[string]string{"gitsync.state": "error", "gitsync.reason": "no_checkouts"}, fresh, true, t0)
		if v.State != "error" || v.Reason != "no_checkouts" || v.Checkouts != nil {
			t.Fatalf("%+v", v)
		}
	})
	t.Run("bad reason and bad state", func(t *testing.T) {
		if v := gitSyncOf(map[string]string{"gitsync.state": "error", "gitsync.reason": "bad reason!"}, fresh, true, t0); v.Reason != "invalid_reason" {
			t.Errorf("%+v", v)
		}
		if v := gitSyncOf(map[string]string{"gitsync.state": "sure"}, fresh, true, t0); v.State != "error" || v.Reason != "invalid_state" {
			t.Errorf("%+v", v)
		}
	})
	t.Run("observed with no rows is an error, not all current", func(t *testing.T) {
		v := gitSyncOf(gsFacts(), fresh, true, t0)
		if v.State != "error" || v.Reason != "no_checkouts" {
			t.Fatalf("%+v", v)
		}
	})
	t.Run("stale at the limit", func(t *testing.T) {
		if v := gitSyncOf(gsFacts(row), edge, true, t0); v.Stale {
			t.Error("exactly 3 probe cycles old is fresh")
		}
		if v := gitSyncOf(gsFacts(row), old, true, t0); !v.Stale || v.State != "observed" {
			t.Errorf("older than 3 probe cycles must be stale: %+v", v)
		}
	})
	t.Run("agent build and dropped", func(t *testing.T) {
		f := gsFacts(row)
		f["gitsync.dropped"] = "2"
		v := gitSyncOf(f, fresh, true, t0)
		if v.AgentBuild == nil || *v.AgentBuild != "abc123" || v.CheckoutsDropped != 2 {
			t.Fatalf("%+v", v)
		}
		if v := gitSyncOf(gsFacts(row), fresh, true, t0); v.CheckoutsDropped != 0 {
			t.Errorf("dropped without the fact: %+v", v)
		}
	})
}

func TestGitSyncMalformedRowsAreCountedNotDropped(t *testing.T) {
	bad := []string{
		gsRow("fetch", "\x00"),             // missing key
		gsRow() + " name=dup",              // duplicate key
		gsRow("behind", "-3"),              // negative
		gsRow("behind", "04"),              // not canonical
		gsRow("origin_main_age_s", "soon"), // not a number
		gsRow("observed_at", "yesterday"),  // bad time
		gsRow("fetch_at", "2026-11-08"),    // bad time
		gsRow("state", "weird"),            // bad state
		gsRow("name", "bad$(id)"),          // charset
		"garbage",                          // no key=value
		gsRow("fetch", "-"),                // ok row without a verdict
		gsRow("fetch_timeout_s", "99999"),  // out of range
		gsRow("name", "-"),                 // no name
		gsRow("dirty", "1.5"),              // not an int
		gsRow("fetch_elapsed_ms", "-9"),    // negative
		gsRow("origin_main_age_s", "-1"),   // negative
	}
	// Ten rows are read at most, so the malformed ones go in chunks of nine beside one good row.
	for i := 0; i < len(bad); i += 9 {
		chunk := bad[i:min(i+9, len(bad))]
		v := gitSyncOf(gsFacts(append(append([]string{}, chunk...), gsRow())...), t0.Add(-time.Minute), true, t0)
		if len(v.Checkouts) != 1 || v.CheckoutsUnparsed != len(chunk) {
			t.Fatalf("chunk %d: rows=%d unparsed=%d, want 1 and %d", i, len(v.Checkouts), v.CheckoutsUnparsed, len(chunk))
		}
	}
	// An eleventh row is never read.
	rows := make([]string, 11)
	for i := range rows {
		rows[i] = gsRow()
	}
	if v := gitSyncOf(gsFacts(rows...), t0.Add(-time.Minute), true, t0); len(v.Checkouts) != 10 {
		t.Fatalf("read %d rows, want 10", len(v.Checkouts))
	}
}

func TestGitSyncRowIgnoresExtraKeysAndKeepsBadSHAsNull(t *testing.T) {
	v := gitSyncOf(gsFacts(gsRow("head", "deadbeef")+" future_key=1"), t0.Add(-time.Minute), true, t0)
	if len(v.Checkouts) != 1 || v.Checkouts[0].Head != nil {
		t.Fatalf("%+v", v.Checkouts)
	}
	if v.Checkouts[0].Sync != "current" {
		t.Errorf("a short head sha must not change the sync verdict: %s", v.Checkouts[0].Sync)
	}
}

func gsFixture(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, &fakeLauncher{})
	mk := func(hid string) model.HostSnapshot {
		return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: hid, Tag: model.TagAgentHost, State: model.HostActive}}
	}
	r.store.snaps = []model.HostSnapshot{mk("node-1"), mk("node-2"), mk("node-3")}
	r.srv.Store = &gsStore{
		fakeStore: r.store,
		facts: map[string]map[string]string{
			"node-1": gsFacts(gsRow(), gsRow("name", "webapp", "behind", "4", "origin_main_age_s", "8000")),
			"node-2": gsFacts(gsRow("fetch", "fetch-auth-hang", "remote_main", "-")),
			// node-3 reports nothing
		},
		at: map[string]time.Time{"node-1": t0.Add(-time.Minute), "node-2": t0.Add(-time.Hour)},
	}
	return r
}

func TestGitSyncRoutes(t *testing.T) {
	r := gsFixture(t)
	for _, path := range []string{"/v1/hosts", "/v1/fleet"} {
		hosts := getDoc(t, r, path, addrMobile, 200)["hosts"].([]any)
		if len(hosts) != 3 {
			t.Fatalf("%s: %d hosts", path, len(hosts))
		}
		g := func(i int) map[string]any {
			m, ok := hosts[i].(map[string]any)["gitsync"].(map[string]any)
			if !ok {
				t.Fatalf("%s host %d: no gitsync object in %v", path, i, hosts[i])
			}
			return m
		}
		a, b, c := g(0), g(1), g(2)
		cos := a["checkouts"].([]any)
		if a["state"] != "observed" || a["stale"] != false || len(cos) != 2 {
			t.Errorf("%s node-1: %v", path, a)
		}
		if cos[0].(map[string]any)["sync"] != "current" || cos[1].(map[string]any)["sync"] != "behind" || cos[1].(map[string]any)["stale"] != true {
			t.Errorf("%s node-1 checkouts: %v", path, cos)
		}
		if b["state"] != "observed" || b["stale"] != true || b["checkouts"].([]any)[0].(map[string]any)["sync"] != "fetch-failed" {
			t.Errorf("%s node-2 (an hour old): %v", path, b)
		}
		if c["state"] != "absent" || c["checkouts"] != nil || c["observed_at"] != nil {
			t.Errorf("%s node-3 must be absent with null checkouts: %v", path, c)
		}
	}
}

func TestGitSyncNoReader(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{{Host: model.Host{Hid: "node-1", RegistryName: "a1", Tag: model.TagAgentHost, State: model.HostActive}}}
	hosts := getDoc(t, r, "/v1/hosts", addrMobile, 200)["hosts"].([]any)
	if _, ok := hosts[0].(map[string]any)["gitsync"]; ok {
		t.Error("gitsync present on /v1/hosts without a reader")
	}
	fl := getDoc(t, r, "/v1/fleet", addrMobile, 200)["hosts"].([]any)
	if v, ok := fl[0].(map[string]any)["gitsync"]; !ok || v != nil {
		t.Errorf("fleet gitsync = %v (present=%v), want null", v, ok)
	}
}
