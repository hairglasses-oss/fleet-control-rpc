package relay

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/conformance"
)

// readKeys lists the dotted JSON keys a struct decodes, so the test reads the
// relay's own anyFrame instead of a copy of its field list.
func readKeys(t reflect.Type, prefix string) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		key := tag
		if prefix != "" {
			key = prefix + "." + tag
		}
		if f.Type.Kind() == reflect.Struct {
			out = append(out, readKeys(f.Type, key)...)
			continue
		}
		out = append(out, key)
	}
	return out
}

// statusConformance: every key the reply socket reads from a frame of this
// kind is present as a string in the fixture. Keys the relay ignores are not
// checked (it ignores unknown fields by design).
func statusConformance(fixture []byte, keys []string) []string {
	shape, err := conformance.Shape(fixture)
	if err != nil {
		return []string{"fixture: " + err.Error()}
	}
	var probs []string
	for _, k := range keys {
		switch t, ok := shape[k]; {
		case !ok:
			probs = append(probs, "missing "+k)
		case t != "string":
			probs = append(probs, k+": got "+t+", want string")
		}
	}
	var f anyFrame
	if err := json.Unmarshal(fixture, &f); err != nil {
		probs = append(probs, "does not decode into anyFrame: "+err.Error())
	}
	return probs
}

var controlKeys = []string{"type", "action", "status", "reason", "from", "orig_msg_id", "msg_id"}

func TestStatusFrameConformance(t *testing.T) {
	// Every key anyFrame reads must be one this test checks on some frame kind.
	userKeys := []string{"type", "from", "msg_id", "message.content"}
	all := map[string]bool{}
	for _, k := range append(append([]string{}, controlKeys...), userKeys...) {
		all[k] = true
	}
	for _, k := range readKeys(reflect.TypeOf(anyFrame{}), "") {
		if !all[k] {
			t.Errorf("anyFrame reads %q, which no conformance check covers", k)
		}
	}
	n := 0
	for _, v := range conformance.Versions() {
		if data, err := conformance.Read(v, conformance.StatusFrame); err == nil {
			ctl, ok := conformance.FrameOfType(data, "control")
			if !ok {
				t.Errorf("%s/%s: no type=control line", v, conformance.StatusFrame)
				continue
			}
			n++
			if p := statusConformance(ctl, controlKeys); len(p) > 0 {
				t.Errorf("%s/%s: %s", v, conformance.StatusFrame, strings.Join(p, "; "))
			}
		}
		if data, err := conformance.Read(v, conformance.NativeFrame); err == nil {
			if u, ok := conformance.FrameOfType(data, "user"); ok {
				if p := statusConformance(u, userKeys); len(p) > 0 {
					t.Errorf("%s/%s (reply read): %s", v, conformance.NativeFrame, strings.Join(p, "; "))
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("no status-frame fixture in any version")
	}
}

func TestStatusFrameConformanceRedControl(t *testing.T) {
	v := conformance.Latest(conformance.StatusFrame)
	data, err := conformance.Read(v, conformance.StatusFrame)
	if err != nil {
		t.Fatal(err)
	}
	ctl, _ := conformance.FrameOfType(data, "control")
	var m map[string]any
	if err := json.Unmarshal(ctl, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "orig_msg_id")
	m["status"] = 7
	b, _ := json.Marshal(m)
	got := strings.Join(statusConformance(b, controlKeys), "; ")
	for _, want := range []string{"missing orig_msg_id", "status: got number"} {
		if !strings.Contains(got, want) {
			t.Errorf("problems %q, want one containing %q", got, want)
		}
	}
}
