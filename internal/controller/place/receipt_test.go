package place

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func mustObj(t *testing.T, s string) map[string]any {
	t.Helper()
	o, err := decodeObject([]byte(s))
	if err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	return o
}

func canonString(t *testing.T, v any) string {
	t.Helper()
	var b bytes.Buffer
	if err := canonical(&b, v); err != nil {
		t.Fatalf("canonical: %v", err)
	}
	return b.String()
}

func TestCanonicalKnownVector(t *testing.T) {
	got := canonString(t, mustObj(t, `{"b":1,"a":[true,null,"é/x"],"c":1.5}`))
	want := `{"a":[true,null,"é/x"],"b":1,"c":1.5}`
	if got != want {
		t.Fatalf("canonical = %s, want %s", got, want)
	}
}

// pythonVector was produced by Python json.dumps(json.loads(in), sort_keys=True,
// separators=(",", ":"), ensure_ascii=False).
func TestCanonicalPythonParity(t *testing.T) {
	in := `{"b":1,"a":[true,null,"é/x\n\u0001\"\\ "],"c":1.5,"d":1e16,"e":0.00001,"f":-0.0,"g":1E2,"h":123456789012345678901234567890,"i":{"z":0.1,"y":[]},"j":1.25e-7,"k":123456.789}`
	want := `{"a":[true,null,"é/x\n\u0001\"\\` + " " + `"],"b":1,"c":1.5,"d":1e+16,"e":1e-05,"f":-0.0,"g":100.0,"h":123456789012345678901234567890,"i":{"y":[],"z":0.1},"j":1.25e-07,"k":123456.789}`
	got := canonString(t, mustObj(t, in))
	if got != want {
		t.Fatalf("canonical mismatch\n got %s\nwant %s", got, want)
	}
	sum := sha256.Sum256([]byte(got))
	if d := "sha256:" + hex.EncodeToString(sum[:]); d != "sha256:bf9d811b646a993114b7265ebe76060dc2bb83a6a7e7d899c8687720340105a1" {
		t.Fatalf("digest %s does not match the Python-computed vector", d)
	}
}

func TestPyFloat(t *testing.T) {
	for _, tc := range []struct {
		in   float64
		want string
	}{
		{0, "0.0"},
		{1, "1.0"},
		{1.5, "1.5"},
		{100, "100.0"},
		{0.0001, "0.0001"},
		{0.00001, "1e-05"},
		{1e15, "1000000000000000.0"},
		{1e16, "1e+16"},
		{1.5e300, "1.5e+300"},
		{-2.5e-7, "-2.5e-07"},
		{123456.789, "123456.789"},
	} {
		got, err := pyFloat(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("pyFloat(%v) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := pyFloat(math.Inf(1)); err == nil {
		t.Error("pyFloat(+Inf) should fail")
	}
}

// TestCanonicalNegativeZero pins Python json.loads parity: the integer
// literal -0 loads as int 0 and dumps as 0, while the float -0.0 dumps as -0.0.
func TestCanonicalNegativeZero(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"n":-0}`, `{"n":0}`},
		{`{"n":-0.0}`, `{"n":-0.0}`},
		{`{"n":0}`, `{"n":0}`},
		{`{"n":-1}`, `{"n":-1}`},
	} {
		if got := canonString(t, mustObj(t, tc.in)); got != tc.want {
			t.Errorf("canonical(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// TestReadReceiptHidInvalid proves a host id that is not a plain name is
// rejected before any path is built, so nothing is read. A valid receipt is
// planted where "../x" would resolve to show it is not picked up.
func TestReadReceiptHidInvalid(t *testing.T) {
	now := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	root := t.TempDir()
	dir := filepath.Join(root, "sub")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeReceipt(t, root, "x", signed(t, passObj("x", now.Add(-time.Hour))))
	long := strings.Repeat("a", 65)
	for _, hid := range []string{"../x", "", ".", "..", "a/b", "-node-1", ".node-1", "NODE-1", "node-1\n", long} {
		rc := ReadReceipt(dir, hid, now)
		if rc.OK || rc.Reason != "receipt hid invalid" || rc.Path != "" {
			t.Errorf("hid %q: got %+v, want not OK, reason %q, empty Path", hid, rc, "receipt hid invalid")
		}
	}
	// Control: a valid name still reaches the file system and reports missing.
	if rc := ReadReceipt(dir, "ag-1.x", now); rc.Reason != "receipt missing" {
		t.Errorf("valid hid: reason %q, want receipt missing", rc.Reason)
	}
}

func TestCanonicalRejectsUnsupported(t *testing.T) {
	var b bytes.Buffer
	if err := canonical(&b, struct{}{}); err == nil {
		t.Fatal("unsupported type should fail")
	}
}

// signed returns a JSON document for obj with a correct digest added.
func signed(t *testing.T, obj map[string]any) []byte {
	t.Helper()
	cp := map[string]any{}
	for k, v := range obj {
		cp[k] = v
	}
	var b bytes.Buffer
	if err := canonical(&b, cp); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b.Bytes())
	cp["digest"] = "sha256:" + hex.EncodeToString(sum[:])
	out, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func passObj(host string, at time.Time) map[string]any {
	return map[string]any{
		"schema":      "fleet-host-verify/v1",
		"host":        host,
		"magicdns":    host + ".tail.example",
		"verified_at": at.UTC().Format("2006-01-02T15:04:05Z"),
		"exit":        json.Number("0"),
		"verdict":     "PASS",
		"counts":      map[string]any{"match": json.Number("3"), "mismatch": json.Number("0"), "unknown": json.Number("0"), "info": json.Number("1")},
		"rows":        []any{map[string]any{"id": "S1.subvol.data", "want": "é<&>", "have": "é<&>", "status": "MATCH"}},
		// Provenance: the commit, probe and name a real run records.
		"repo_head":    testHead,
		"probe_sha256": "6a422e21629a65fc33f0d1e2c3b4a5968778695a4b3c2d1e0f9a8b7c6d5e4f30",
	}
}

const testHead = "0123456789abcdef0123456789abcdef01234567"

func writeReceipt(t *testing.T, dir, hid string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, hid), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, hid, "latest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadReceiptTable(t *testing.T) {
	now := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Hour)
	mod := func(f func(m map[string]any)) []byte {
		o := passObj("node-3", fresh)
		f(o)
		return signed(t, o)
	}
	tampered := func() []byte {
		o := passObj("node-3", fresh)
		o["rows"] = []any{}
		b := signed(t, o)
		return bytes.Replace(b, []byte(`"rows":[]`), []byte(`"rows":[1]`), 1)
	}()
	tests := []struct {
		name   string
		data   []byte // nil: no file
		ok     bool
		reason string
	}{
		{"pass", signed(t, passObj("node-3", fresh)), true, ""},
		{"missing", nil, false, "receipt missing"},
		{"not json", []byte("{nope"), false, "receipt unreadable: "},
		{"not an object", []byte(`[1,2]`), false, "receipt unreadable: not a JSON object"},
		{"trailing data", []byte(`{} {}`), false, "receipt unreadable: trailing data"},
		{"missing schema", mod(func(m map[string]any) { delete(m, "schema") }), false, "receipt unreadable: field schema is not a string"},
		{"exit not number", mod(func(m map[string]any) { m["exit"] = "0" }), false, "receipt unreadable: field exit is not a number"},
		{"schema v2", mod(func(m map[string]any) { m["schema"] = "fleet-host-verify/v2" }), false, "receipt schema fleet-host-verify/v2"},
		{"other host", signed(t, passObj("node-4", fresh)), false, "receipt host node-4 != node-3"},
		{"digest mismatch", tampered, false, "receipt digest mismatch"},
		{"no digest", func() []byte {
			b, _ := json.Marshal(passObj("node-3", fresh))
			return b
		}(), false, "receipt digest mismatch"},
		{"mismatch verdict", mod(func(m map[string]any) { m["verdict"] = "MISMATCH"; m["exit"] = json.Number("1") }), false, "receipt verdict MISMATCH exit 1"},
		{"unknown verdict", mod(func(m map[string]any) { m["verdict"] = "UNKNOWN"; m["exit"] = json.Number("3") }), false, "receipt verdict UNKNOWN exit 3"},
		{"mismatch verdict exit 0", mod(func(m map[string]any) { m["verdict"] = "MISMATCH" }), false, "receipt verdict MISMATCH exit 0"},
		{"unknown verdict exit 0", mod(func(m map[string]any) { m["verdict"] = "UNKNOWN" }), false, "receipt verdict UNKNOWN exit 0"},
		{"empty verdict exit 0", mod(func(m map[string]any) { m["verdict"] = "" }), false, "receipt verdict  exit 0"},
		{"lower-case pass exit 0", mod(func(m map[string]any) { m["verdict"] = "pass" }), false, "receipt verdict pass exit 0"},
		{"pass with nonzero exit", mod(func(m map[string]any) { m["exit"] = json.Number("1") }), false, "receipt verdict PASS exit 1"},
		{"bad verified_at", mod(func(m map[string]any) { m["verified_at"] = "yesterday" }), false, "receipt unreadable: verified_at"},
		{"stale", signed(t, passObj("node-3", now.Add(-model.ReceiptMaxAge-time.Minute))), false, "receipt stale 168h1m0s"},
		{"exactly at max age", signed(t, passObj("node-3", now.Add(-model.ReceiptMaxAge))), true, ""},
		{"exactly now", signed(t, passObj("node-3", now)), true, ""},
		{"one second in future", signed(t, passObj("node-3", now.Add(time.Second))), false, "receipt verified_at is in the future"},
		{"far future", signed(t, passObj("node-3", now.Add(365*24*time.Hour))), false, "receipt verified_at is in the future"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.data != nil {
				writeReceipt(t, dir, "node-3", tc.data)
			}
			rc := ReadReceipt(dir, "node-3", now)
			if rc.OK != tc.ok {
				t.Fatalf("OK = %v (reason %q), want %v", rc.OK, rc.Reason, tc.ok)
			}
			if tc.ok {
				if rc.Reason != "" || rc.Verdict != "PASS" || rc.Exit != 0 || rc.Host != "node-3" || rc.VerifiedAt.IsZero() || !strings.HasPrefix(rc.Digest, "sha256:") {
					t.Fatalf("bad OK receipt: %+v", rc)
				}
			} else if !strings.HasPrefix(rc.Reason, tc.reason) {
				t.Fatalf("Reason = %q, want prefix %q", rc.Reason, tc.reason)
			}
			if rc.Path != filepath.Join(dir, "node-3", "latest.json") {
				t.Fatalf("Path = %q", rc.Path)
			}
		})
	}
}

// Each mutation has the same last-key-wins value and digest as the control.
// JSON ambiguity must be refused before checking that otherwise valid digest.
func TestReadReceiptRejectsDuplicateKeys(t *testing.T) {
	now := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	control := signed(t, passObj("node-3", now.Add(-time.Hour)))
	for _, tc := range []struct {
		name, original, replacement string
	}{
		{"host", `"host":"node-3"`, `"host":"wrong","host":"node-3"`},
		{"escaped host", `"host":"node-3"`, `"ho\u0073t":"wrong","host":"node-3"`},
		{"verdict", `"verdict":"PASS"`, `"verdict":"MISMATCH","verdict":"PASS"`},
		{"nested row", `"status":"MATCH"`, `"status":"UNKNOWN","status":"MATCH"`},
		{"nested counts", `"unknown":0`, `"unknown":1,"unknown":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeReceipt(t, dir, "node-3", control)
			if rc := ReadReceipt(dir, "node-3", now); !rc.OK {
				t.Fatalf("control refused: %+v", rc)
			}
			mutated := bytes.Replace(control, []byte(tc.original), []byte(tc.replacement), 1)
			if bytes.Equal(mutated, control) {
				t.Fatal("mutation did not change the control")
			}
			var lastWins map[string]any
			dec := json.NewDecoder(bytes.NewReader(mutated))
			dec.UseNumber()
			if err := dec.Decode(&lastWins); err != nil {
				t.Fatal(err)
			}
			if _, ok := checkDigest(lastWins); !ok {
				t.Fatal("mutation must preserve the last-key-wins digest")
			}
			writeReceipt(t, dir, "node-3", mutated)
			rc := ReadReceipt(dir, "node-3", now)
			if rc.OK || !strings.Contains(rc.Reason, "duplicate JSON key") {
				t.Fatalf("ambiguous receipt not rejected: %+v", rc)
			}
		})
	}
}

func TestDecodeObjectUniqueKeysAndMalformedContainers(t *testing.T) {
	// Keys may repeat in separate objects; only duplicate members are invalid.
	if _, err := decodeObject([]byte(`{"rows":[{"id":"a"},{"id":"b"}],"empty":[]}`)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"a":`, `{"a":[1,}`, `{"a":{"b":1]}`, `{"a":1,}`, `{"a":[]`} {
		if _, err := decodeObject([]byte(raw)); err == nil {
			t.Fatalf("malformed container accepted: %s", raw)
		}
	}
}

// TestReadReceiptLiveMismatchCopy reads a verbatim copy of a real
// fleet-host-verify receipt (node-1, verdict MISMATCH). Its digest recomputes
// cleanly, so the rejection comes from the verdict check, not the digest.
func TestReadReceiptLiveMismatchCopy(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "node-1-mismatch-latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	obj := mustObj(t, string(raw))
	if got, ok := checkDigest(obj); !ok {
		t.Fatalf("live receipt digest does not recompute: got %s want %v", got, obj["digest"])
	}
	dir := t.TempDir()
	writeReceipt(t, dir, "node-1", raw)
	now := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	rc := ReadReceipt(dir, "node-1", now)
	if rc.OK || rc.Reason != "receipt verdict MISMATCH exit 1" {
		t.Fatalf("got OK=%v reason=%q, want not OK with verdict MISMATCH exit 1", rc.OK, rc.Reason)
	}
	if rc.Verdict != "MISMATCH" || rc.Exit != 1 || rc.Host != "node-1" || rc.Digest != obj["digest"] {
		t.Fatalf("receipt fields not populated: %+v", rc)
	}
	// Same file read for the wrong host: host check fires first.
	writeReceipt(t, dir, "node-9", raw)
	if rc := ReadReceipt(dir, "node-9", now); rc.Reason != "receipt host node-1 != node-9" {
		t.Fatalf("wrong-host reason = %q", rc.Reason)
	}
}

func TestCheckDigestIgnoresDigestKey(t *testing.T) {
	o := mustObj(t, `{"a":1,"digest":"sha256:00"}`)
	got, ok := checkDigest(o)
	if ok || !strings.HasPrefix(got, "sha256:") || len(got) != len("sha256:")+64 {
		t.Fatalf("got %q ok=%v", got, ok)
	}
	o["digest"] = got
	if _, ok := checkDigest(o); !ok {
		t.Fatal("digest should verify once set to the computed value")
	}
	o["digest"] = json.Number("1")
	if _, ok := checkDigest(o); ok {
		t.Fatal("non-string digest must not verify")
	}
}
