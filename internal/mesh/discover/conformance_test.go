package discover

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/conformance"
)

// TestRegistryConformance: every measured registry row still carries every field
// discovery needs, with the types it decodes.
func TestRegistryConformance(t *testing.T) {
	n := 0
	for _, v := range conformance.Versions() {
		raw, err := conformance.Read(v, conformance.RegistryRow)
		if err != nil {
			continue
		}
		n++
		if p := CheckRegistryRow(raw); len(p) > 0 {
			t.Errorf("%s/%s: %s", v, conformance.RegistryRow, strings.Join(p, "; "))
		}
	}
	if n == 0 {
		t.Fatal("no registry-row fixture in any version")
	}
}

// TestRegistryConformanceRedControl: the check must fail on a row that lost a
// required field or changed a type, so a green run means something.
func TestRegistryConformanceRedControl(t *testing.T) {
	v := conformance.Latest(conformance.RegistryRow)
	raw, err := conformance.Read(v, conformance.RegistryRow)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(f func(map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		b, _ := json.Marshal(m)
		return b
	}
	cases := []struct {
		name string
		row  []byte
		want string
	}{
		{"missing sessionId", mutate(func(m map[string]any) { delete(m, "sessionId") }), "missing sessionId"},
		{"missing messagingSocketPath", mutate(func(m map[string]any) { delete(m, "messagingSocketPath") }), "missing messagingSocketPath"},
		{"procStart as number", mutate(func(m map[string]any) { m["procStart"] = 12 }), "procStart: got number"},
		{"pid as string", mutate(func(m map[string]any) { m["pid"] = "100001" }), "pid: got string"},
		{"spare as string", mutate(func(m map[string]any) { m["spare"] = "yes" }), "spare: got string"},
		{"not an object", []byte(`[1,2]`), "not a JSON object"},
	}
	for _, c := range cases {
		got := strings.Join(CheckRegistryRow(c.row), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: problems %q, want one containing %q", c.name, got, c.want)
		}
	}
	// An added key is not a problem for discovery (unknown fields are ignored),
	// but Diff must report it, which is what the live verb prints.
	extra := mutate(func(m map[string]any) { m["brandNewField"] = true })
	if p := CheckRegistryRow(extra); len(p) != 0 {
		t.Errorf("added key: problems %v, want none", p)
	}
	ws, _ := conformance.Shape(raw)
	gs, _ := conformance.Shape(extra)
	if _, added, _ := conformance.Diff(ws, gs); !reflect.DeepEqual(added, []string{"brandNewField"}) {
		t.Errorf("Diff added = %v, want [brandNewField]", added)
	}
}

// TestRegistryReadsMatchStruct keeps RegistryReads and registryEntry in step.
func TestRegistryReadsMatchStruct(t *testing.T) {
	var tags []string
	rt := reflect.TypeOf(registryEntry{})
	for i := 0; i < rt.NumField(); i++ {
		tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
		if tag != "" && tag != "-" {
			tags = append(tags, tag)
		}
	}
	var keys []string
	for _, f := range RegistryReads {
		keys = append(keys, f.Key)
	}
	sort.Strings(tags)
	sort.Strings(keys)
	if !reflect.DeepEqual(tags, keys) {
		t.Fatalf("registryEntry json keys %v != RegistryReads keys %v", tags, keys)
	}
}
