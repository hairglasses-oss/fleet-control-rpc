package api

import (
	"bytes"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestFlagEnabled(t *testing.T) {
	tests := []struct {
		val  string
		set  bool
		want bool
	}{
		{"1", true, true},
		{"", true, false},
		{"", false, false},
		{"true", true, false},
		{"yes", true, false},
		{" 1", true, false},
		{"1 ", true, false},
		{"01", true, false},
		{"0", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.val, func(t *testing.T) {
			if tc.set {
				t.Setenv("FCP_MULTIHOST", tc.val)
			} else {
				t.Setenv("FCP_MULTIHOST", "")
			}
			if got := FlagEnabled(); got != tc.want {
				t.Errorf("FlagEnabled() with %q = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
	// Read on every call: flipping the variable flips the answer.
	t.Setenv("FCP_MULTIHOST", "1")
	if !FlagEnabled() {
		t.Fatal("not enabled")
	}
	t.Setenv("FCP_MULTIHOST", "0")
	if FlagEnabled() {
		t.Error("cached value")
	}
	// A Server with no Flag func consults the environment.
	r := newRig(t, &fakeLauncher{})
	r.srv.Flag = nil
	r.h = r.srv.Handler()
	t.Setenv("FCP_MULTIHOST", "yes")
	if w := r.do("GET", "/v1/healthz", addrNode2, nil); w.Code != 503 {
		t.Errorf("env off: %d", w.Code)
	}
	t.Setenv("FCP_MULTIHOST", "1")
	if w := r.do("GET", "/v1/healthz", addrNode2, nil); w.Code != 200 {
		t.Errorf("env on: %d", w.Code)
	}
}

func TestNewPlacementID(t *testing.T) {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	zeros := bytes.NewReader(make([]byte, 10))
	ones := bytes.NewReader(bytes.Repeat([]byte{0xff}, 10))

	vectors := []struct {
		name string
		at   time.Time
		rnd  *bytes.Reader
		want string
	}{
		{"epoch, zero entropy", time.UnixMilli(0), zeros, strings.Repeat("0", 26)},
		{"one ms", time.UnixMilli(1), bytes.NewReader(make([]byte, 10)), "00000000010000000000000000"},
		{"all ones entropy", time.UnixMilli(0), ones, strings.Repeat("0", 10) + strings.Repeat("z", 16)},
		// The ULID specification's example timestamp, lower-cased.
		{"spec timestamp", time.UnixMilli(1469918176385), bytes.NewReader(make([]byte, 10)), "01aryz6s41" + strings.Repeat("0", 16)},
		{"before epoch clamps", time.UnixMilli(-5), bytes.NewReader(make([]byte, 10)), strings.Repeat("0", 26)},
	}
	for _, v := range vectors {
		if got := NewPlacementID(v.at, v.rnd); got != v.want {
			t.Errorf("%s: %q, want %q", v.name, got, v.want)
		}
	}

	rnd := bytes.NewReader(bytes.Repeat([]byte{0x9c, 0x31, 0x77, 0x02, 0xee}, 100))
	base := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	a := NewPlacementID(base, rnd)
	b := NewPlacementID(base.Add(time.Millisecond), rnd)
	for _, id := range []string{a, b} {
		if len(id) != 26 {
			t.Errorf("%q has %d chars", id, len(id))
		}
		for _, c := range id {
			if !strings.ContainsRune(alphabet, c) {
				t.Errorf("%q: %q outside the Crockford alphabet", id, c)
			}
		}
		// The agent refuses a placement id that does not match this.
		if id != strings.ToLower(id) {
			t.Errorf("%q is not lower case", id)
		}
	}
	if !(a < b) {
		t.Errorf("ids 1ms apart do not sort by time: %q %q", a, b)
	}
	var ids []string
	for i := 0; i < 50; i++ {
		ids = append(ids, NewPlacementID(base.Add(time.Duration(i)*time.Millisecond), rnd))
	}
	if !sort.StringsAreSorted(ids) {
		t.Error("50 consecutive-ms ids are not in lexical order")
	}
	// Same millisecond, different entropy: different ids.
	if x, y := NewPlacementID(base, rnd), NewPlacementID(base, rnd); x == y {
		t.Error("two ids with different entropy collided")
	}
	// A failing reader falls back to crypto/rand rather than a fixed id.
	bad := errReader{}
	if x, y := NewPlacementID(base, bad), NewPlacementID(base, bad); len(x) != 26 || x == y {
		t.Errorf("fallback ids %q %q", x, y)
	}
	// nil reader uses crypto/rand.
	if id := NewPlacementID(base, nil); len(id) != 26 {
		t.Errorf("nil rnd: %q", id)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

func TestExecWhois(t *testing.T) {
	const withComputed = `{"Node":{"Name":"studio-host-2.example.invalid.","ComputedName":"Studio-Host-2","Tags":["tag:agent-host"],"Addresses":["198.51.100.2/32","fd7a::2/128"]},"UserProfile":{"LoginName":"tagged-devices"}}`
	const renamed = `{"Node":{"Name":"old-label.example.invalid.","ComputedName":"Laptop-Renamed","Tags":["tag:mobile"],"Addresses":["198.51.100.4/32"]}}`
	const nameOnly = `{"Node":{"Name":"Studio-Host.example.invalid.","Tags":null,"Addresses":["198.51.100.1/32"]}}`
	tests := []struct {
		name    string
		out     string
		err     error
		remote  string
		want    Node
		wantErr bool
		wantArg string
	}{
		{
			"computed name wins, lower-cased", withComputed, nil, "198.51.100.2:51234",
			Node{Name: "studio-host-2", Tags: []string{"tag:agent-host"}, IP: "198.51.100.2"},
			false, "198.51.100.2",
		},
		// ComputedName differs from the first label of Name (a renamed node):
		// ComputedName is the one reported.
		{
			"computed name differs from Name label", renamed, nil, "198.51.100.4:1",
			Node{Name: "laptop-renamed", Tags: []string{"tag:mobile"}, IP: "198.51.100.4"},
			false, "198.51.100.4",
		},
		{
			"falls back to first label of Name", nameOnly, nil, "198.51.100.1:1",
			Node{Name: "studio-host", IP: "198.51.100.1"},
			false, "198.51.100.1",
		},
		{"ipv6 remote", nameOnly, nil, "[fd7a::1]:443", Node{Name: "studio-host", IP: "198.51.100.1"}, false, "fd7a::1"},
		{"no port", nameOnly, nil, "198.51.100.1", Node{Name: "studio-host", IP: "198.51.100.1"}, false, "198.51.100.1"},
		{"command error", "", errors.New("exit 1"), "198.51.100.3:1", Node{}, true, "198.51.100.3"},
		{"not json", "no such node", nil, "198.51.100.3:1", Node{}, true, "198.51.100.3"},
		{"no name at all", `{"Node":{"Tags":["tag:agent-host"]}}`, nil, "198.51.100.3:1", Node{}, true, "198.51.100.3"},
		{"empty address", nameOnly, nil, "", Node{}, true, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{out: []byte(tc.out), err: tc.err}
			got, err := ExecWhois{Runner: fr}.Whois(t.Context(), tc.remote)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				if !reflect.DeepEqual(got, Node{}) {
					t.Errorf("error must yield the zero Node, got %+v", got)
				}
			} else if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			if tc.wantArg != "" {
				want := []string{"tailscale", "whois", "--json", tc.wantArg}
				if len(fr.calls) != 1 || !reflect.DeepEqual(fr.calls[0], want) {
					t.Errorf("argv %v, want %v", fr.calls, want)
				}
			}
		})
	}
	if _, err := (ExecWhois{}).Whois(t.Context(), "1.2.3.4:5"); err == nil {
		t.Error("nil runner must error")
	}
}

func TestExecWhoisThroughMiddleware(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.srv.Whois = ExecWhois{Runner: &fakeRunner{err: errors.New("tailscaled down")}}
	r.h = r.srv.Handler()
	if w := r.do("GET", "/v1/hosts", addrNode2, nil); w.Code != 403 {
		t.Errorf("runner error: %d", w.Code)
	}
	if len(r.logs) == 0 {
		t.Error("a whois failure should be logged")
	}
}

func TestStaticWhois(t *testing.T) {
	if n, err := whoisTable.Whois(t.Context(), addrNode2); err != nil || n.Name != "studio-host-2" {
		t.Errorf("%+v %v", n, err)
	}
	if _, err := whoisTable.Whois(t.Context(), addrNobody); err == nil {
		t.Error("unknown ip resolved")
	}
	if !(Node{Tags: []string{"tag:a"}}).HasTag("tag:a") || (Node{Tags: []string{"tag:ab"}}).HasTag("tag:a") {
		t.Error("HasTag must match exactly")
	}
}
