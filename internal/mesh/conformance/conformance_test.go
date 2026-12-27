package conformance

import (
	"reflect"
	"strings"
	"testing"
)

// TestFixtureIntegrity: each version directory names its own version and its
// SHA256SUMS matches its files, so a hand edit of a measured fixture shows.
func TestFixtureIntegrity(t *testing.T) {
	vs := Versions()
	if len(vs) == 0 {
		t.Fatal("no fixture versions embedded")
	}
	for _, v := range vs {
		got, err := Read(v, VersionFile)
		if err != nil || strings.TrimSpace(string(got)) != v {
			t.Errorf("%s/VERSION = %q (%v), want %q", v, got, err, v)
		}
		want, err := Sums(v)
		if err != nil {
			t.Fatal(err)
		}
		have, err := Read(v, SumsFile)
		if err != nil {
			t.Errorf("%s: no %s", v, SumsFile)
			continue
		}
		if string(have) != want {
			t.Errorf("%s/%s is stale; want:\n%s", v, SumsFile, want)
		}
	}
}

func TestShapeAndDiff(t *testing.T) {
	s, err := Shape([]byte(`{"a":1,"b":"x","c":null,"d":{"e":true},"f":[1]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a": "number", "b": "string", "c": "null", "d": "object", "d.e": "bool", "f": "array"}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("Shape = %v, want %v", s, want)
	}
	g := map[string]string{"a": "string", "b": "string", "z": "number"}
	missing, added, changed := Diff(map[string]string{"a": "number", "b": "string", "c": "null"}, g)
	if !reflect.DeepEqual(missing, []string{"c"}) || !reflect.DeepEqual(added, []string{"z"}) || !reflect.DeepEqual(changed, []string{"a: want number, got string"}) {
		t.Fatalf("Diff = %v %v %v", missing, added, changed)
	}
	if _, err := Shape([]byte(`[1]`)); err == nil {
		t.Fatal("Shape of an array: want an error")
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"2.1.317", "2.1.322", -1}, {"2.1.322", "2.1.317", 1}, {"2.1.9", "2.1.10", -1}, {"2.1.317", "2.1.317", 0}, {"2.2", "2.1.999", 1}} {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	vs := Versions()
	for i := 1; i < len(vs); i++ {
		if CompareVersions(vs[i-1], vs[i]) >= 0 {
			t.Fatalf("Versions not ascending: %v", vs)
		}
	}
}
