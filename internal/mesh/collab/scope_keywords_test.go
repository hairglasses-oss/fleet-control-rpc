package collab

import "testing"

func TestScopeKeywordsEnvExtendsBuiltin(t *testing.T) {
	a := AgentCandidate{Name: "zzz-widget-lead"}
	t.Setenv(EnvScopeKeywords, "")
	_, base := classifyAndScoreScope(a, []string{"scope-a"})
	t.Setenv(EnvScopeKeywords, `{"scope-a":[" Widget "]}`)
	if sc, n := classifyAndScoreScope(a, []string{"scope-a"}); sc != "scope-a" || n <= base {
		t.Fatalf("configured keyword not applied: %q %d", sc, n)
	}
}

func TestScopeKeywordsEnvMalformedKeepsBuiltin(t *testing.T) {
	for _, raw := range []string{"{not json", "[]", `{"scope-a":"x"}`, "null"} {
		t.Setenv(EnvScopeKeywords, "")
		_, base := classifyAndScoreScope(AgentCandidate{Name: "zzz-widget-lead"}, []string{"scope-a"})
		t.Setenv(EnvScopeKeywords, raw)
		if _, n := classifyAndScoreScope(AgentCandidate{Name: "zzz-widget-lead"}, []string{"scope-a"}); n != base {
			t.Fatalf("%q: malformed value must add nothing, got score %d want %d", raw, n, base)
		}
		if _, n := classifyAndScoreScope(AgentCandidate{Name: "alpha-swarm-1"}, []string{"scope-a"}); n <= base {
			t.Fatalf("%q: built-in keyword lost", raw)
		}
	}
}

func TestDefaultScopesAreGeneric(t *testing.T) {
	for _, sc := range defaultScopes {
		if _, ok := scopeKeywords[sc]; !ok {
			t.Fatalf("default scope %q has no keyword row", sc)
		}
	}
}
