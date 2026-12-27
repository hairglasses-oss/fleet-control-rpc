package wire

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Native capture: the
// envelope attribute order and the top-level field set.
func TestFrameMatchesNativeShape(t *testing.T) {
	f, err := NewFrame("uds:/run/user/1000/cc-socks/1682329.sock", "orch-fleet-mesh", ModePrompting, "PROBE-NATIVE-01 line one\nline two")
	if err != nil {
		t.Fatal(err)
	}
	line, err := f.Line()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(line), "\n") || strings.Count(string(line), "\n") != 1 {
		t.Fatalf("not one line: %q", line)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"msgV", "msg_id", "type", "message", "priority", "from"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %s", k)
		}
	}
	if m["msgV"] != float64(1) || m["type"] != "user" || m["priority"] != "next" {
		t.Fatalf("fields: %v", m)
	}
	content := m["message"].(map[string]any)["content"].(string)
	want := "<cross-session-message from=\"uds:/run/user/1000/cc-socks/1682329.sock\" from-name=\"orch-fleet-mesh\" from-mode=\"prompting\">\nPROBE-NATIVE-01 line one\nline two\n</cross-session-message>"
	if content != want {
		t.Fatalf("envelope:\n%s\nwant\n%s", content, want)
	}
}

func TestSafeName(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"orch fleet mesh", 0, "orch-fleet-mesh"},
		{"orch-fleet-mesh", 0, "orch-fleet-mesh"},
		{`node-2"q`, 0, "node-2-q"},
		{"node-2<x>", 0, "node-2-x"},
		{"a - b", 0, "a-b"},
		{"-lead", 0, "lead"},
		{"  ._x", 0, "x"},
		{"node-2/äpi", 0, "node-2/-pi"},
		{"a\nb", 0, "a-b"},
		{"", 0, ""},
		{`"<>"`, 0, ""},
		{strings.Repeat("n", 90), 0, strings.Repeat("n", 80)},
		{"abc def", 5, "abc-d"},
		{"abc  def", 4, "abc"},
	}
	for _, c := range cases {
		got := SafeName(c.in, c.max)
		if got != c.want {
			t.Errorf("SafeName(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
		if got != "" && ValidateName(got) != nil {
			t.Errorf("SafeName(%q) = %q fails ValidateName", c.in, got)
		}
	}
}

func FuzzSafeNameAlwaysValid(f *testing.F) {
	for _, s := range []string{"orch fleet mesh", `x"y`, "<>", "‮", "-", "a\x00b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got := SafeName(s, 0); got != "" && ValidateName(got) != nil {
			t.Fatalf("SafeName(%q) = %q fails ValidateName", s, got)
		}
	})
}

func TestValidateNameRefusesBreakers(t *testing.T) {
	ok := []string{"node-2/api-worker", "orch-fleet-mesh", "a", "host.b_c:1", strings.Repeat("n", 80)}
	bad := []string{"", `node-2"q`, "node-2<x>", "node-2 api worker", "node-2/äpi", strings.Repeat("n", 81), "-lead", "a\nb"}
	for _, n := range ok {
		if err := ValidateName(n); err != nil {
			t.Errorf("%q refused: %v", n, err)
		}
	}
	for _, n := range bad {
		if err := ValidateName(n); err == nil {
			t.Errorf("%q accepted", n)
		}
	}
	if _, err := NewFrame("uds:/x.sock", `node-2"q`, ModePrompting, "hi"); err == nil {
		t.Fatal("NewFrame accepted a quote in the name")
	}
	if _, err := NewFrame("/x.sock", "ok", ModePrompting, "hi"); err == nil {
		t.Fatal("NewFrame accepted a from without uds: prefix")
	}
}

func TestCheckText(t *testing.T) {
	cases := map[string]bool{
		"hello\n\tworld":                      true,
		"":                                    false,
		"   ":                                 false,
		"bad\x01ctrl":                         false,
		"zero​width":                          false,
		"has </cross-session-message> inside": false,
		"ok " + strings.Repeat("x", 3996):     true,
		"ok " + strings.Repeat("x", 3998):     false,
		"bad\xff\xfeutf8":                     false,
	}
	for body, want := range cases {
		err := CheckText(body, 0)
		if (err == nil) != want {
			t.Errorf("%q: err=%v want ok=%v", truncate(body, 30), err, want)
		}
	}
}

// A fake receiver that reads to EOF then closes with nothing (the measured
// accept/refuse/hold behaviour).
func fakeInbox(t *testing.T, got chan<- []byte) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "1.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 1<<16)
			var all []byte
			for {
				n, err := c.Read(buf)
				all = append(all, buf[:n]...)
				if err != nil {
					break
				}
			}
			c.Close()
			got <- all
		}
	}()
	return path
}

func TestDeliverQueued(t *testing.T) {
	got := make(chan []byte, 1)
	path := fakeInbox(t, got)
	f, _ := NewFrame("uds:"+path, "node-1/x", ModePrompting, "hello")
	line, _ := f.Line()
	v, reason, back := Deliver(context.Background(), path, line, 2*time.Second)
	if v != Queued || len(back) != 0 {
		t.Fatalf("verdict %s (%s) back=%q", v, reason, back)
	}
	select {
	case b := <-got:
		if string(b) != string(line) {
			t.Fatalf("receiver got %q", b)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("receiver got nothing")
	}
	if s, why := Probe(path); s != "ok" {
		t.Fatalf("probe %s: %s", s, why)
	}
	if s, _ := Probe(filepath.Join(t.TempDir(), "none.sock")); s != "dead" {
		t.Fatalf("probe of a missing socket = %s", s)
	}
}

func TestDeliverUnknownWhenNoSocket(t *testing.T) {
	v, _, _ := Deliver(context.Background(), filepath.Join(t.TempDir(), "x.sock"), []byte("{}\n"), time.Second)
	if v != Unknown {
		t.Fatalf("verdict %s", v)
	}
}

// Bidi isolates (U+2066..U+2069) reorder displayed text like the embedding
// controls do; mesh-relay.md says CheckText refuses bidi format characters.
func TestCheckTextRefusesBidiIsolates(t *testing.T) {
	for _, r := range []rune{0x202e, 0x2066, 0x2067, 0x2068, 0x2069} {
		if err := CheckText("a"+string(r)+"b", 0); err == nil {
			t.Errorf("U+%04X accepted", r)
		}
	}
}
