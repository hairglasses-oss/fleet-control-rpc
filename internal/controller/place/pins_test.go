package place

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// A mobile host is otherwise eligible (agent-host tag, fresh evidence, free
// seats) and must still be rejected, with exactly one reason.
func TestEligibleRejectsMobileState(t *testing.T) {
	snap := snapOf("node-1")
	snap.Host.State = model.HostMobile
	c := Eligible(snap, model.Request{}, t0, okReceipt("node-1"))
	if c.Eligible {
		t.Fatalf("mobile host eligible: %+v", c)
	}
	if want := []string{"state mobile"}; !reflect.DeepEqual(c.Reasons, want) {
		t.Fatalf("reasons = %q, want %q", c.Reasons, want)
	}
	// Control: the same snapshot in state active is eligible.
	snap.Host.State = model.HostActive
	if c := Eligible(snap, model.Request{}, t0, okReceipt("node-1")); !c.Eligible || len(c.Reasons) != 0 {
		t.Fatalf("active control not eligible: %+v", c)
	}
}

// The control characters Python json.dumps(ensure_ascii=False) escapes: \r \t
// \b \f with short escapes, every other control char below 0x20 as \u00xx
// with lower-case hex. DEL (0x7f) and non-ASCII stay raw.
func TestCanonicalControlCharEscapes(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"cr", "a\rb", `"a\rb"`},
		{"tab", "a\tb", `"a\tb"`},
		{"backspace", "a\bb", `"a\bb"`},
		{"formfeed", "a\fb", `"a\fb"`},
		{"newline", "a\nb", `"a\nb"`},
		{"u001f", "a\x1fb", `"a\u001fb"`},
		{"u0000", "a\x00b", `"a\u0000b"`},
		{"u000b", "a\vb", `"a\u000bb"`},
		{"u001b", "a\x1bb", `"a\u001bb"`},
		{"del raw", "a\x7fb", "\"a\x7fb\""},
		{"quote and backslash", `a"\b`, `"a\"\\b"`},
	}
	for _, tc := range cases {
		if got := canonString(t, tc.in); got != tc.want {
			t.Errorf("%s: canonical(%q) = %s, want %s", tc.name, tc.in, got, tc.want)
		}
		// Object keys take the same path.
		if got := canonString(t, map[string]any{tc.in: nil}); got != "{"+tc.want+":null}" {
			t.Errorf("%s: key canonical = %s", tc.name, got)
		}
	}
}

// hidPattern boundaries through ReadReceipt: 64 characters is the longest
// accepted id, an underscore is a legal character, 65 is rejected.
func TestReadReceiptHidBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	root := t.TempDir()
	long64 := "a" + strings.Repeat("b", 63)
	if len(long64) != 64 {
		t.Fatalf("test setup: len = %d", len(long64))
	}
	for _, hid := range []string{long64, "a_b", "0", "a.b-c_d"} {
		writeReceipt(t, root, hid, signed(t, passObj(hid, now.Add(-time.Hour))))
		rc := ReadReceipt(root, hid, now)
		if !rc.OK || rc.Host != hid {
			t.Errorf("hid %q (len %d): got %+v, want OK", hid, len(hid), rc)
		}
	}
	// Control: one character longer is rejected before the filesystem.
	rc := ReadReceipt(root, long64+"c", now)
	if rc.OK || rc.Reason != "receipt hid invalid" {
		t.Errorf("65-char hid: got %+v", rc)
	}
}

// A candidate whose load is NaN sorts after one with a numeric load, whatever
// the input order and even when the NaN host has the smaller hid.
func TestRankNaNLoadSortsLast(t *testing.T) {
	nan := cand("a-nan", 2, math.NaN(), 16, false)
	num := cand("z-num", 2, 5, 16, false)
	req := model.Request{}
	for name, in := range map[string][]model.Candidate{
		"nan first":  {nan, num},
		"nan second": {num, nan},
	} {
		if got := hids(Rank(in, req)); got != "z-num,a-nan" {
			t.Errorf("%s: order = %s, want z-num,a-nan", name, got)
		}
	}
	// A numeric load beats NaN even when it is far above the other numeric one.
	busy := cand("m-busy", 2, 1e6, 16, false)
	if got := hids(Rank([]model.Candidate{nan, busy}, req)); got != "m-busy,a-nan" {
		t.Errorf("busy vs nan: order = %s", got)
	}
	// Two NaN hosts fall through to hid ascending: the order is deterministic.
	nan2 := cand("b-nan", 2, math.NaN(), 16, false)
	if got := hids(Rank([]model.Candidate{nan2, nan}, req)); got != "a-nan,b-nan" {
		t.Errorf("two NaN: order = %s", got)
	}
}
