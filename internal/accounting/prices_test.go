package accounting

import (
	"math"
	"testing"
)

// realHaiku is the modelUsage of a real `claude -p --model claude-haiku-5-5
// --output-format json` result captured from a live host (Claude Code
// 2.1.323), reduced to the fields the check reads plus total_cost_usd.
const realHaiku = `{"type":"result","session_id":"s","total_cost_usd":0.011218700000000002,
 "usage":{"input_tokens":2,"output_tokens":4,"service_tier":"standard"},
 "modelUsage":{"claude-haiku-5-5":{"inputTokens":2,"outputTokens":4,"cacheReadInputTokens":0,"cacheCreationInputTokens":89732,
 "webSearchRequests":0,"costUSD":0.011218700000000002,"cacheCreationEphemeral5mInputTokens":89732,
 "cacheCreationEphemeral1hInputTokens":0,"canonicalModel":"claude-haiku-5-5","costBasis":"list"}}}`

func TestCheckReportRealHaikuResult(t *testing.T) {
	c := CheckReport("claude", []byte(realHaiku))
	if c.USD == nil || c.Basis != BasisLowerBound || c.Version != PriceVersion {
		t.Fatalf("check %+v", c)
	}
	if math.Abs(*c.USD-0.0112187) > 1e-9 {
		t.Fatalf("recomputed %.10f, reported 0.0112187", *c.USD)
	}
	reported := 0.011218700000000002
	if v, _ := Compare(&reported, c); v != VerdictWithin {
		t.Fatalf("real result not within: %s", v)
	}
}

func TestCheckReportEveryTokenClass(t *testing.T) {
	// claude-opus-5-5: 1000 in x4 + 2000 out x20 + 100000 read x0.2 + 10000 5m x5 + 5000 1h x8 = 0.154
	raw := `{"modelUsage":{"claude-opus-5-5":{"inputTokens":1000,"outputTokens":2000,"cacheReadInputTokens":100000,
 "cacheCreationInputTokens":15000,"cacheCreationEphemeral5mInputTokens":10000,"cacheCreationEphemeral1hInputTokens":5000,"costBasis":"list"},
 "claude-sonnet-5-5":{"inputTokens":0,"outputTokens":100000}}}`
	c := CheckReport("claude", []byte(raw))
	if c.USD == nil || c.Basis != BasisRecomputed || math.Abs(*c.USD-(0.154+1.0)) > 1e-12 {
		t.Fatalf("check %+v", c)
	}
}

func TestCheckReportRefusesWhatItCannotPrice(t *testing.T) {
	for _, tc := range []struct{ name, provider, raw, basis string }{
		{"codex", "codex-1", `{"threadUsage":{"threadId":"t","estimatedUsageUsdMicros":1}}`, BasisProviderOnly},
		{"no breakdown", "claude", `{"type":"result","total_cost_usd":1}`, BasisNoBreakdown},
		{"unpriced", "claude", `{"modelUsage":{"claude-opus-4-1":{"inputTokens":5}}}`, BasisUnpriced},
		{"web search", "claude", `{"modelUsage":{"claude-opus-5-5":{"inputTokens":5,"webSearchRequests":2}}}`, BasisWebSearch},
		{"fast", "claude", `{"usage":{"speed":"fast"},"modelUsage":{"claude-opus-5-5":{"inputTokens":5}}}`, BasisFastMode},
		{"not list", "claude", `{"modelUsage":{"claude-opus-5-5":{"inputTokens":5,"costBasis":"negotiated"}}}`, BasisNotList},
		{"no ttl split", "claude", `{"modelUsage":{"claude-opus-5-5":{"cacheCreationInputTokens":5}}}`, BasisNoTTLSplit},
		{"split disagrees", "claude", `{"modelUsage":{"claude-opus-5-5":{"cacheCreationInputTokens":5,"cacheCreationEphemeral5mInputTokens":1,"cacheCreationEphemeral1hInputTokens":1}}}`, BasisNoTTLSplit},
		{"negative", "claude", `{"modelUsage":{"claude-opus-5-5":{"inputTokens":-5}}}`, BasisInvalid},
		{"fraction", "claude", `{"modelUsage":{"claude-opus-5-5":{"outputTokens":1.5}}}`, BasisInvalid},
		{"garbage", "claude", `not json`, BasisInvalid},
	} {
		c := CheckReport(tc.provider, []byte(tc.raw))
		if c.USD != nil || c.Basis != tc.basis {
			t.Errorf("%s: got %+v want basis %s and no value", tc.name, c, tc.basis)
		}
	}
}

func TestCompare(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	exact := SpendCheck{USD: f(1), Basis: BasisRecomputed}
	lower := SpendCheck{USD: f(1), Basis: BasisLowerBound}
	for _, tc := range []struct {
		name     string
		reported *float64
		check    SpendCheck
		want     string
	}{
		{"equal", f(1), exact, VerdictWithin},
		{"4.9% high", f(1.049), exact, VerdictWithin},
		{"5.1% high", f(1.051), exact, VerdictOutside},
		{"5.1% low", f(0.949), exact, VerdictOutside},
		{"lower bound, 3x above", f(3), lower, VerdictWithin},
		{"lower bound, 6% below", f(0.94), lower, VerdictBelow},
		{"abs floor", f(0.00005), SpendCheck{USD: f(0), Basis: BasisRecomputed}, VerdictWithin},
		{"zero check, real spend", f(0.5), SpendCheck{USD: f(0), Basis: BasisRecomputed}, VerdictOutside},
		{"unknown reported", nil, exact, VerdictUnchecked},
		{"unknown check", f(1), SpendCheck{Basis: BasisProviderOnly}, VerdictUnchecked},
	} {
		if got, _ := Compare(tc.reported, tc.check); got != tc.want {
			t.Errorf("%s: got %s want %s", tc.name, got, tc.want)
		}
	}
}
