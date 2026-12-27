package model

import (
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeScope(t *testing.T) {
	got, err := NormalizeScope([]string{" /r/a/b/ ", "/r/a/./c", "/r/a/b", "repo:example-repo/internal"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/r/a/b", "/r/a/c", "repo:example-repo/internal"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if got, err := NormalizeScope(nil); got != nil || err != nil {
		t.Fatalf("nil scope: %v %v", got, err)
	}
	many := make([]string, MaxScopePaths+1)
	for i := range many {
		many[i] = "/p" + strings.Repeat("x", i)
	}
	for name, in := range map[string][]string{
		"root":    {"/"},
		"dot":     {"./"},
		"empty":   {"/a", " "},
		"control": {"/a\nb"},
		"long":    {"/" + strings.Repeat("a", MaxScopePathLen)},
		"many":    many,
	} {
		if _, err := NormalizeScope(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestScopesOverlap(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"/r/a", "/r/a", true},
		{"/r/a", "/r/a/b.go", true},
		{"/r/a/b.go", "/r/a", true},
		{"/r/a", "/r/ab", false},
		{"/r/ab", "/r/a", false},
		{"/r/a/b", "/r/a/c", false},
	} {
		if got := ScopesOverlap(c.a, c.b); got != c.want {
			t.Errorf("ScopesOverlap(%q,%q)=%v want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestScopeConflict(t *testing.T) {
	claims := []ScopeClaim{
		{PlacementID: "p-mine", Holder: "h/me", State: PlRunning, Scope: []string{"/r/a"}},
		{PlacementID: "p-other", Holder: "h/other", State: PlRunning, Scope: []string{"/r/x", "/r/a/b"}},
		{PlacementID: "p-later", Holder: "h/third", State: PlRunning, Scope: []string{"/r/a"}},
	}
	c, mine, theirs, ok := ScopeConflict([]string{"/r/a"}, "h/me", claims)
	if !ok || c.PlacementID != "p-other" || mine != "/r/a" || theirs != "/r/a/b" {
		t.Fatalf("got %v %q %q %v", c.PlacementID, mine, theirs, ok)
	}
	if _, _, _, ok := ScopeConflict([]string{"/r/q"}, "h/me", claims); ok {
		t.Fatal("disjoint scope conflicted")
	}
	if _, _, _, ok := ScopeConflict([]string{"/r/a"}, "h/me", claims[:1]); ok {
		t.Fatal("own claim conflicted")
	}
}
