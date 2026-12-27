package accounting

import (
	"strings"
	"testing"
	"time"
)

func TestProviderNativeDollarProjection(t *testing.T) {
	for _, tc := range []struct {
		provider, slot, raw string
		want                float64
	}{
		{"claude", "acct-01", `{"type":"result","session_id":"session-1","total_cost_usd":2.5}`, 2.5},
		{"codex-1", "codex-acct-01", `{"threadUsage":{"threadId":"session-1","estimatedUsageUsdMicros":2500000}}`, 2.5},
		{"codex-2", "codex-acct-02", `{"threadUsage":{"threadId":"session-1","estimatedUsageUsdMicros":0}}`, 0},
	} {
		b := Binding{Provider: tc.provider, AccountSlot: tc.slot, SessionID: "session-1"}
		got, err := Project(b, []byte(tc.raw))
		if err != nil || got.USD == nil || *got.USD != tc.want {
			t.Fatalf("%s: %+v %v", tc.provider, got, err)
		}
		if !got.Identified {
			t.Fatalf("%s: matched report not marked identified", tc.provider)
		}
		b.SessionID = "different"
		if _, err := Project(b, []byte(tc.raw)); err == nil {
			t.Fatal("wrong session accepted")
		}
	}
	b := Binding{Provider: "codex-1", AccountSlot: "codex-acct-01", SessionID: "session-1"}
	for _, raw := range []string{`{}`, `{"threadUsage":null}`, `{"threadUsage":{"threadId":"session-1","total_tokens":40000}}`} {
		r, e := Project(b, []byte(raw))
		if e != nil || r.USD != nil {
			t.Fatal("missing dollars became known", r, e)
		}
		if r.Identified != strings.Contains(raw, "threadId") {
			t.Fatal("identity flag wrong for", raw, r)
		}
	}
	for _, raw := range []string{`{} {}`, `{"threadUsage":{"threadId":"session-1","estimatedUsageUsdMicros":-1}}`, `{"threadUsage":{"threadId":"session-1","estimatedUsageUsdMicros":1.2}}`} {
		if _, e := Project(b, []byte(raw)); e == nil {
			t.Fatal("invalid report accepted")
		}
	}
	start := time.Date(2026, 11, 8, 7, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	rate, spend := 0.45, 2.5
	if got := Total(&rate, &spend, &start, &end); got == nil || *got != 3.4 {
		t.Fatalf("total %v", got)
	}
	if Total(&rate, nil, &start, &end) != nil {
		t.Fatal("unknown spend treated as zero")
	}
}
