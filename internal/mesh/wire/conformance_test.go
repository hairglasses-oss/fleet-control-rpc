package wire

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/conformance"
)

// frameConformance returns why fixture (a native user frame) and the frame this
// package writes differ: a fixture key Frame does not know, or a key or type
// mismatch between the two shapes. Empty means the relay writes exactly what a
// native sender writes.
func frameConformance(fixture []byte) []string {
	var probs []string
	dec := json.NewDecoder(bytes.NewReader(fixture))
	dec.DisallowUnknownFields()
	var f Frame
	if err := dec.Decode(&f); err != nil {
		probs = append(probs, "fixture does not decode strictly into wire.Frame: "+err.Error())
	}
	ours, err := NewFrame("uds:/run/user/1000/cc-socks/1.sock", "probe-sender", ModePrompting, "x")
	if err != nil {
		return append(probs, "NewFrame: "+err.Error())
	}
	line, err := ours.Line()
	if err != nil {
		return append(probs, "Line: "+err.Error())
	}
	want, err := conformance.Shape(fixture)
	if err != nil {
		return append(probs, "fixture shape: "+err.Error())
	}
	got, err := conformance.Shape(line)
	if err != nil {
		return append(probs, "our shape: "+err.Error())
	}
	missing, added, changed := conformance.Diff(want, got)
	for _, k := range missing {
		probs = append(probs, "native frame has "+k+", ours does not")
	}
	for _, k := range added {
		probs = append(probs, "ours has "+k+", the native frame does not")
	}
	probs = append(probs, changed...)
	return probs
}

func TestFrameConformance(t *testing.T) {
	n := 0
	for _, v := range conformance.Versions() {
		data, err := conformance.Read(v, conformance.NativeFrame)
		if err != nil {
			continue
		}
		user, ok := conformance.FrameOfType(data, "user")
		if !ok {
			t.Errorf("%s/%s: no type=user line", v, conformance.NativeFrame)
			continue
		}
		n++
		if p := frameConformance(user); len(p) > 0 {
			t.Errorf("%s/%s: %s", v, conformance.NativeFrame, strings.Join(p, "; "))
		}
		// The auth line, when the fixture has one, keeps its two-key shape; the
		// relay sends none on Linux.
		if auth, ok := conformance.FrameOfType(data, "auth"); ok {
			s, err := conformance.Shape(auth)
			if err != nil || len(s) != 2 || s["type"] != "string" || s["token"] != "string" {
				t.Errorf("%s auth line shape %v, want {type:string token:string}", v, s)
			}
		}
	}
	if n == 0 {
		t.Fatal("no native-frame fixture in any version")
	}
}

// TestFrameConformanceRedControl: an unknown key, a missing key and a changed
// type in a copy of the native frame must each fail.
func TestFrameConformanceRedControl(t *testing.T) {
	v := conformance.Latest(conformance.NativeFrame)
	data, err := conformance.Read(v, conformance.NativeFrame)
	if err != nil {
		t.Fatal(err)
	}
	user, _ := conformance.FrameOfType(data, "user")
	mutate := func(f func(map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(user, &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		b, _ := json.Marshal(m)
		return b
	}
	cases := []struct {
		name, want string
		row        []byte
	}{
		{"unknown key", "brandNewField", mutate(func(m map[string]any) { m["brandNewField"] = 1 })},
		{"unknown nested key", "message.attachments", mutate(func(m map[string]any) { m["message"].(map[string]any)["attachments"] = []any{} })},
		{"missing priority", "ours has priority", mutate(func(m map[string]any) { delete(m, "priority") })},
		{"msgV as string", "msgV: want string, got number", mutate(func(m map[string]any) { m["msgV"] = "1" })},
	}
	for _, c := range cases {
		got := strings.Join(frameConformance(c.row), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: problems %q, want one containing %q", c.name, got, c.want)
		}
	}
}
