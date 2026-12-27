package model

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var pt0 = time.Date(2026, 11, 12, 20, 0, 0, 0, time.UTC)

func i64(v int64) *int64 { return &v }

func slot(label, state string, at time.Time) ProviderSlot {
	return ProviderSlot{Slot: label, State: state, ObservedAt: at}
}

func report(at time.Time, name string, blk ProviderBlock) ProvidersBody {
	return ProvidersBody{Schema: SchemaProviders, ObservedAt: at, Providers: map[string]ProviderBlock{name: blk}}
}

// feed applies reports in order the way the store does and returns the record.
func feed(t *testing.T, steps ...step) *ProvidersRecord {
	t.Helper()
	var rec *ProvidersRecord
	for _, s := range steps {
		if err := s.body.Validate("node-2", s.now); err != nil {
			t.Fatalf("validate: %v", err)
		}
		m := MergeProviders(rec, s.body, s.now)
		rec = &m
	}
	return rec
}

type step = struct {
	now  time.Time
	body ProvidersBody
}

func judgeCodex(rec *ProvidersRecord, now time.Time) ProviderJudgment {
	var pr *ProviderRecord
	if rec != nil {
		if p, ok := rec.Providers["codex"]; ok {
			pr = &p
		}
	}
	return JudgeProvider(pr, now)
}

func handoff(id string, reset *int64, at time.Time) ProviderHandoff {
	return ProviderHandoff{ID: id, Reason: "usage_limit", ResetEpoch: reset, ObservedAt: at}
}

// A handoff with no reset epoch is retained server-side and ends only by an OK
// slot observed later than the handoff.
func TestNullResetHandoffEndsOnlyByLaterOKSlot(t *testing.T) {
	hAt := pt0
	rec := feed(t, step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", nil, hAt)}})})
	if j := judgeCodex(rec, pt0); j.State != ProviderWalled || j.Until != nil || j.Since == nil || !j.Since.Equal(hAt) {
		t.Fatalf("fresh null-reset handoff: %+v", j)
	}
	// 30 days of nothing: not report age, not elapsed time.
	if j := judgeCodex(rec, pt0.Add(30*24*time.Hour)); j.State != ProviderWalled {
		t.Fatalf("after 30 days: %+v, want walled", j)
	}
	// A later report that omits the handoff and has no OK slot keeps it.
	later := pt0.Add(time.Hour)
	rec = feed(t,
		step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", nil, hAt)}})},
		step{later, report(later, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotWalled, later)}})},
	)
	if j := judgeCodex(rec, later); j.State != ProviderWalled || !strings.Contains(j.Reason, "handoff") {
		t.Fatalf("report omitting the handoff: %+v, want walled by handoff", j)
	}
	// An empty block (no slots, no handoffs) does not clear it either.
	rec = feed(t,
		step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", nil, hAt)}})},
		step{later, report(later, "codex", ProviderBlock{})},
	)
	if j := judgeCodex(rec, later); j.State != ProviderWalled {
		t.Fatalf("empty block: %+v, want walled", j)
	}
	// An OK slot observed EARLIER than the handoff does not clear it.
	rec = feed(t,
		step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", nil, hAt)}})},
		step{later, report(later, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotOK, hAt.Add(-time.Minute))}})},
	)
	if j := judgeCodex(rec, later); j.State != ProviderWalled {
		t.Fatalf("OK slot older than the handoff: %+v, want walled", j)
	}
	// An OK slot observed at exactly the handoff time does not clear it (strictly later).
	rec = feed(t,
		step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", nil, hAt)}})},
		step{later, report(later, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotOK, hAt)}})},
	)
	if j := judgeCodex(rec, later); j.State != ProviderWalled {
		t.Fatalf("OK slot at the handoff time: %+v, want walled", j)
	}
	// An OK slot observed later clears it.
	rec = feed(t,
		step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", nil, hAt)}})},
		step{later, report(later, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotOK, hAt.Add(time.Minute))}})},
	)
	if j := judgeCodex(rec, later); j.State != ProviderOK {
		t.Fatalf("OK slot later than the handoff: %+v, want ok", j)
	}
	// Once cleared it stays cleared when the host re-sends the old row, and when
	// the OK slot later goes away.
	l2 := later.Add(time.Hour)
	rec = feed(t,
		step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", nil, hAt)}})},
		step{later, report(later, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotOK, hAt.Add(time.Minute))}})},
		step{l2, report(l2, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotUnknown, l2)}, Handoffs: []ProviderHandoff{handoff("h1", nil, hAt)}})},
	)
	if j := judgeCodex(rec, l2); j.State != ProviderUnknown {
		t.Fatalf("re-sent cleared handoff: %+v, want unknown (not walled)", j)
	}
}

func TestResetEpochHandoffExpires(t *testing.T) {
	reset := pt0.Add(2 * time.Hour)
	rec := feed(t, step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", i64(reset.Unix()), pt0)}})})
	j := judgeCodex(rec, reset.Add(-time.Second))
	if j.State != ProviderWalled || j.Until == nil || !j.Until.Equal(reset) {
		t.Fatalf("before the epoch: %+v", j)
	}
	if j := judgeCodex(rec, reset); j.State == ProviderWalled {
		t.Fatalf("at the epoch: %+v, want not walled", j)
	}
	if j := judgeCodex(rec, reset.Add(time.Hour)); j.State == ProviderWalled {
		t.Fatalf("after the epoch: %+v, want not walled", j)
	}
	// A later OK slot read ends a handoff that has a reset too.
	l := pt0.Add(30 * time.Minute)
	rec = feed(t,
		step{pt0, report(pt0, "codex", ProviderBlock{Handoffs: []ProviderHandoff{handoff("h1", i64(reset.Unix()), pt0)}})},
		step{l, report(l, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotOK, l)}})},
	)
	if j := judgeCodex(rec, l); j.State != ProviderOK {
		t.Fatalf("OK slot after a reset-handoff: %+v", j)
	}
}

func TestUnknownIsNotWalled(t *testing.T) {
	if j := judgeCodex(nil, pt0); j.State != ProviderUnknown {
		t.Errorf("no report: %+v", j)
	}
	rec := feed(t, step{pt0, report(pt0, "codex", ProviderBlock{})})
	if j := judgeCodex(rec, pt0); j.State != ProviderUnknown || !strings.Contains(j.Reason, "empty") {
		t.Errorf("empty block: %+v", j)
	}
	rec = feed(t, step{pt0, report(pt0, "codex", ProviderBlock{Slots: []ProviderSlot{slot("a", SlotUnknown, pt0), slot("b", SlotUnknown, pt0)}})})
	if j := judgeCodex(rec, pt0); j.State != ProviderUnknown {
		t.Errorf("only UNKNOWN slots: %+v", j)
	}
	rec = feed(t, step{pt0, report(pt0, "codex", ProviderBlock{Slots: []ProviderSlot{slot("a", SlotWalled, pt0), slot("b", SlotUnknown, pt0)}})})
	if j := judgeCodex(rec, pt0); j.State != ProviderUnknown {
		t.Errorf("WALLED plus UNKNOWN: %+v, want unknown (not every slot is unusable)", j)
	}
	// A stale block of walled slots is no longer positive evidence.
	rec = feed(t, step{pt0, report(pt0, "codex", ProviderBlock{Slots: []ProviderSlot{slot("a", SlotWalled, pt0)}})})
	if j := judgeCodex(rec, pt0.Add(ProvidersFreshFor)); j.State != ProviderWalled {
		t.Errorf("at the freshness limit: %+v, want still walled", j)
	}
	if j := judgeCodex(rec, pt0.Add(ProvidersFreshFor+time.Second)); j.State != ProviderUnknown || !strings.Contains(j.Reason, "stale") {
		t.Errorf("stale report: %+v, want unknown", j)
	}
	// And a stale OK block is unknown too, never ok.
	rec = feed(t, step{pt0, report(pt0, "codex", ProviderBlock{Slots: []ProviderSlot{slot("a", SlotOK, pt0)}})})
	if j := judgeCodex(rec, pt0.Add(time.Hour)); j.State != ProviderUnknown {
		t.Errorf("stale ok: %+v", j)
	}
}

func TestUnusableSlotsAreWalledOneOKIsOK(t *testing.T) {
	blk := ProviderBlock{Slots: []ProviderSlot{slot("a", SlotStale, pt0), slot("b", SlotNotLoggedIn, pt0), slot("c", SlotWalled, pt0)}}
	rec := feed(t, step{pt0, report(pt0, "codex", blk)})
	if j := judgeCodex(rec, pt0); j.State != ProviderWalled || j.Until != nil {
		t.Errorf("all unusable: %+v, want walled with unknown end", j)
	}
	only := ProviderBlock{Slots: []ProviderSlot{slot("a", SlotStale, pt0), slot("b", SlotNotLoggedIn, pt0)}}
	if j := judgeCodex(feed(t, step{pt0, report(pt0, "codex", only)}), pt0); j.State != ProviderWalled {
		t.Errorf("STALE and NOT_LOGGED_IN only: %+v, want walled", j)
	}
	blk.Slots = append(blk.Slots, slot("d", SlotOK, pt0))
	if j := judgeCodex(feed(t, step{pt0, report(pt0, "codex", blk)}), pt0); j.State != ProviderOK {
		t.Errorf("one OK among them: %+v, want ok", j)
	}
	// All WALLED with a reset each: the wall ends at the earliest reset.
	e1, e2 := pt0.Add(time.Hour), pt0.Add(3*time.Hour)
	w := ProviderBlock{Slots: []ProviderSlot{
		{Slot: "a", State: SlotWalled, ResetEpoch: i64(e2.Unix()), ObservedAt: pt0},
		{Slot: "b", State: SlotWalled, ResetEpoch: i64(e1.Unix()), ObservedAt: pt0},
	}}
	if j := judgeCodex(feed(t, step{pt0, report(pt0, "codex", w)}), pt0); j.State != ProviderWalled || j.Until == nil || !j.Until.Equal(e1) {
		t.Errorf("all walled with resets: %+v, want until %v", j, e1)
	}
}

func TestHandoffBeatsOKSlotOlderThanIt(t *testing.T) {
	h := handoff("h1", nil, pt0.Add(time.Minute))
	blk := ProviderBlock{Slots: []ProviderSlot{slot("a", SlotOK, pt0)}, Handoffs: []ProviderHandoff{h}}
	if j := judgeCodex(feed(t, step{pt0.Add(time.Minute), report(pt0.Add(time.Minute), "codex", blk)}), pt0.Add(time.Minute)); j.State != ProviderWalled {
		t.Errorf("OK slot older than an active handoff: %+v, want walled", j)
	}
}

func TestMergeKeepsOtherProviderAndCapsHandoffs(t *testing.T) {
	rec := feed(t,
		step{pt0, report(pt0, "claude", ProviderBlock{Slots: []ProviderSlot{slot("acct-04", SlotOK, pt0)}})},
		step{pt0.Add(time.Second), report(pt0, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotWalled, pt0)}})},
	)
	if len(rec.Providers["claude"].Slots) != 1 {
		t.Fatalf("claude block lost by a codex-only report: %+v", rec.Providers)
	}
	var hs []ProviderHandoff
	for i := 0; i < maxStoredHandoffs+5; i++ {
		hs = append(hs, handoff("h"+strings.Repeat("x", 1)+string(rune('a'+i%26))+string(rune('a'+i/26)), nil, pt0.Add(time.Duration(i)*time.Second)))
	}
	var r *ProvidersRecord
	for i := 0; i < len(hs); i += maxProviderHandoffs {
		end := min(i+maxProviderHandoffs, len(hs))
		m := MergeProviders(r, report(pt0, "codex", ProviderBlock{Handoffs: hs[i:end]}), pt0)
		r = &m
	}
	if n := len(r.Providers["codex"].Handoffs); n != maxStoredHandoffs {
		t.Fatalf("stored handoffs %d, want cap %d", n, maxStoredHandoffs)
	}
	if j := judgeCodex(r, pt0); j.State != ProviderWalled {
		t.Fatalf("capped handoffs: %+v", j)
	}
}

func TestValidate(t *testing.T) {
	ok := func() ProvidersBody {
		return report(pt0, "codex", ProviderBlock{Slots: []ProviderSlot{slot("codex-acct-01", SlotOK, pt0)}, Handoffs: []ProviderHandoff{handoff("h1", nil, pt0)}})
	}
	if err := ok().Validate("node-2", pt0); err != nil {
		t.Fatalf("good body: %v", err)
	}
	bad := map[string]func(b *ProvidersBody){
		"email in slot label":  func(b *ProvidersBody) { b.Providers["codex"].Slots[0].Slot = "me@example.com" },
		"at in slot label":     func(b *ProvidersBody) { b.Providers["codex"].Slots[0].Slot = "codex@01" },
		"path in slot label":   func(b *ProvidersBody) { b.Providers["codex"].Slots[0].Slot = "/home/x/.codex/auth.json" },
		"at in handoff id":     func(b *ProvidersBody) { b.Providers["codex"].Handoffs[0].ID = "a@b" },
		"unknown provider":     func(b *ProvidersBody) { b.Providers["gemini"] = ProviderBlock{} },
		"no providers":         func(b *ProvidersBody) { b.Providers = nil },
		"bad schema":           func(b *ProvidersBody) { b.Schema = "x" },
		"wrong host":           func(b *ProvidersBody) { b.Host = "node-9" },
		"bad slot state":       func(b *ProvidersBody) { b.Providers["codex"].Slots[0].State = "ok" },
		"free text reason":     func(b *ProvidersBody) { b.Providers["codex"].Slots[0].Reason = "Bearer abc def" },
		"zero reset":           func(b *ProvidersBody) { b.Providers["codex"].Handoffs[0].ResetEpoch = i64(0) },
		"future slot time":     func(b *ProvidersBody) { b.Providers["codex"].Slots[0].ObservedAt = pt0.Add(time.Hour) },
		"missing handoff time": func(b *ProvidersBody) { b.Providers["codex"].Handoffs[0].ObservedAt = time.Time{} },
		"missing body time":    func(b *ProvidersBody) { b.ObservedAt = time.Time{} },
		"duplicate slot": func(b *ProvidersBody) {
			blk := b.Providers["codex"]
			blk.Slots = append(blk.Slots, blk.Slots[0])
			b.Providers["codex"] = blk
		},
	}
	for name, mut := range bad {
		b := ok()
		mut(&b)
		err := b.Validate("node-2", pt0)
		if !errors.Is(err, ErrBadProviders) {
			t.Errorf("%s: err %v, want ErrBadProviders", name, err)
			continue
		}
		if strings.Contains(err.Error(), "me@example.com") || strings.Contains(err.Error(), "auth.json") || strings.Contains(err.Error(), "Bearer") {
			t.Errorf("%s: the error echoes the offending value: %v", name, err)
		}
	}
}
