package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func aslot(label, acct, state string, at time.Time) ProviderSlot {
	return ProviderSlot{Slot: label, Account: acct, State: state, ObservedAt: at}
}

// arec is a stored one-provider record received at recv.
func arec(recv time.Time, prov string, pr ProviderRecord) ProvidersRecord {
	pr.ReceivedAt = recv
	return ProvidersRecord{ReceivedAt: recv, ObservedAt: recv, Providers: map[string]ProviderRecord{prov: pr}}
}

func slots(s ...ProviderSlot) ProviderRecord { return ProviderRecord{Slots: s} }

func TestJudgeAccounts(t *testing.T) {
	now := pt0
	sec := func(n int) time.Time { return now.Add(-time.Duration(n) * time.Second) }
	old := now.Add(-ProvidersFreshFor - time.Minute)
	cases := []struct {
		name      string
		recs      map[string]ProvidersRecord
		want      string // state of codex account "acct-a"
		wantHost  string
		wantEntry bool // false: the account is not named by any record
	}{
		{"fresh ok", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(10)))),
		}, ProviderOK, "node-1", true},
		{"newest wins: walled after ok", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(40)))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotWalled, sec(10)))),
		}, ProviderWalled, "node-2", true},
		{"newest wins: ok after walled", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(10)))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotWalled, sec(40)))),
		}, ProviderOK, "node-1", true},
		{"equal time: walled wins", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(10)))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotWalled, sec(10)))),
		}, ProviderWalled, "node-2", true},
		{"stale block ignored", map[string]ProvidersRecord{
			"node-1": arec(old, "codex", slots(aslot("c1", "acct-a", SlotWalled, old))),
		}, ProviderUnknown, "", true},
		{"stale block with a recent slot time is still ignored", map[string]ProvidersRecord{
			"node-1": arec(old, "codex", slots(aslot("c1", "acct-a", SlotWalled, sec(5)))),
		}, ProviderUnknown, "", true},
		{"fresh block, old slot reading ignored", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotWalled, old))),
		}, ProviderUnknown, "", true},
		{"stale walled does not beat a fresh ok", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(20)))),
			"node-2": arec(old, "codex", slots(aslot("c1", "acct-a", SlotWalled, old))),
		}, ProviderOK, "node-1", true},
		{"STALE slot never walls", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotStale, sec(10)))),
		}, ProviderUnknown, "", true},
		{"NOT_LOGGED_IN and UNKNOWN never wall", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotNotLoggedIn, sec(10)), aslot("c2", "acct-a", SlotUnknown, sec(9)))),
		}, ProviderUnknown, "", true},
		{"newer STALE does not unset an older ok", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(30)))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotStale, sec(5)))),
		}, ProviderOK, "node-1", true},
		{"active handoff with the account walls despite a fresh ok elsewhere", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(5)))),
			"node-2": arec(old, "codex", ProviderRecord{Handoffs: []ProviderHandoff{{ID: "h1", Account: "acct-a", ObservedAt: old}}}),
		}, ProviderWalled, "node-2", true},
		{"handoff cleared by a later ok on its own host does not wall", map[string]ProvidersRecord{
			"node-2": arec(sec(5), "codex", ProviderRecord{
				Slots:    []ProviderSlot{aslot("c1", "acct-a", SlotUnknown, sec(5))},
				Handoffs: []ProviderHandoff{{ID: "h1", Account: "acct-a", ObservedAt: sec(60)}}, LastOKAt: ptime(sec(30)),
			}),
		}, ProviderUnknown, "", true},
		{"handoff without an account names no account", map[string]ProvidersRecord{
			"node-2": arec(sec(5), "codex", ProviderRecord{Handoffs: []ProviderHandoff{{ID: "h1", ObservedAt: sec(5)}}}),
		}, "", "", false},
		{"slot without an account names no account", map[string]ProvidersRecord{
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "", SlotWalled, sec(5)))),
		}, "", "", false},
	}
	for _, c := range cases {
		got, ok := JudgeAccounts(c.recs, now)["codex"]["acct-a"]
		if ok != c.wantEntry {
			t.Errorf("%s: entry present=%v, want %v", c.name, ok, c.wantEntry)
			continue
		}
		if !ok {
			continue
		}
		if got.State != c.want || got.Host != c.wantHost {
			t.Errorf("%s: got %s on %q, want %s on %q", c.name, got.State, got.Host, c.want, c.wantHost)
		}
	}
}

func ptime(t time.Time) *time.Time { return &t }

func aslotR(label, acct, state string, at time.Time, reset time.Time) ProviderSlot {
	s := aslot(label, acct, state, at)
	s.ResetEpoch = i64(reset.Unix())
	return s
}

// A walled Codex home writes no new rate-limit records, so its newest reading
// ages while the wall stands: a WALLED slot whose reset is still ahead stays
// evidence in a fresh block; a passed reset or an OK reading does not.
func TestJudgeAccountsHeldWall(t *testing.T) {
	now := pt0
	fresh := now.Add(-5 * time.Second)
	old := now.Add(-4 * 24 * time.Hour)
	cases := []struct {
		name, want, host string
		recs             map[string]ProvidersRecord
	}{
		{"old walled reading with a future reset holds", ProviderWalled, "node-2", map[string]ProvidersRecord{
			"node-2": arec(fresh, "codex", slots(aslotR("c1", "acct-a", SlotWalled, old, now.Add(48*time.Hour)))),
		}},
		{"old walled reading with a passed reset is ignored", ProviderUnknown, "", map[string]ProvidersRecord{
			"node-2": arec(fresh, "codex", slots(aslotR("c1", "acct-a", SlotWalled, old, now.Add(-time.Minute)))),
		}},
		{"old walled reading in a stale block is ignored", ProviderUnknown, "", map[string]ProvidersRecord{
			"node-2": arec(now.Add(-ProvidersFreshFor-time.Second), "codex", slots(aslotR("c1", "acct-a", SlotWalled, old, now.Add(48*time.Hour)))),
		}},
		{"old OK reading never holds", ProviderUnknown, "", map[string]ProvidersRecord{
			"node-2": arec(fresh, "codex", slots(aslot("c1", "acct-a", SlotOK, old))),
		}},
		{"a newer held wall beats an older held wall", ProviderWalled, "node-1", map[string]ProvidersRecord{
			"node-1": arec(fresh, "codex", slots(aslotR("c1", "acct-a", SlotWalled, now.Add(-2*time.Hour), now.Add(6*24*time.Hour)))),
			"node-2": arec(fresh, "codex", slots(aslotR("c1", "acct-a", SlotWalled, old, now.Add(48*time.Hour)))),
		}},
		{"a newer fresh OK beats an older held wall", ProviderOK, "node-1", map[string]ProvidersRecord{
			"node-1": arec(fresh, "codex", slots(aslot("c1", "acct-a", SlotOK, fresh))),
			"node-2": arec(fresh, "codex", slots(aslotR("c1", "acct-a", SlotWalled, old, now.Add(48*time.Hour)))),
		}},
	}
	for _, c := range cases {
		got := JudgeAccounts(c.recs, now)["codex"]["acct-a"]
		if got.State != c.want || got.Host != c.host {
			t.Errorf("%s: got %s on %q, want %s on %q", c.name, got.State, got.Host, c.want, c.host)
		}
	}
}

// The live case: node-2's own reading of acct-a (4 days old) says the
// wall resets in 2 days; node-1's newer reading of the same account says 6 days.
// node-2 stays walled on its own evidence, but its until is the newer reading's.
func TestOverlayExtendsWalledUntil(t *testing.T) {
	now := pt0
	fresh := now.Add(-5 * time.Second)
	old := now.Add(-4 * 24 * time.Hour)
	near, far := now.Add(48*time.Hour), now.Add(6*24*time.Hour)
	node1 := arec(fresh, "codex", slots(aslotR("c1", "acct-a", SlotWalled, now.Add(-2*time.Hour), far)))
	node2 := arec(fresh, "codex", slots(aslotR("c2", "acct-a", SlotWalled, old, near)))
	cases := []struct {
		name       string
		recs       map[string]ProvidersRecord
		hid        string
		wantUntil  *time.Time // nil: until must be nil
		wantReason string
	}{
		{
			"older own reading takes the newer account reset",
			map[string]ProvidersRecord{"node-1": node1, "node-2": node2},
			"node-2", &far,
			"all 1 slots unusable (walled 1, stale 0, not logged in 0); until from newer reading of account acct-a on node-1",
		},
		{
			"newest reading's host keeps its own reset",
			map[string]ProvidersRecord{"node-1": node1, "node-2": node2},
			"node-1", &far,
			"all 1 slots unusable (walled 1, stale 0, not logged in 0)",
		},
		{"an older account reading never shortens a wall", map[string]ProvidersRecord{
			"node-1": arec(fresh, "codex", slots(aslotR("c1", "acct-a", SlotWalled, now.Add(-2*time.Hour), near))),
			"node-2": arec(fresh, "codex", slots(aslotR("c2", "acct-a", SlotWalled, old, far))),
		}, "node-2", &far, "all 1 slots unusable (walled 1, stale 0, not logged in 0)"},
		{"own unknown end stays unknown", map[string]ProvidersRecord{
			"node-1": node1,
			"node-2": arec(fresh, "codex", slots(aslot("c2", "acct-a", SlotWalled, old))),
		}, "node-2", nil, "all 1 slots unusable (walled 1, stale 0, not logged in 0)"},
		{"earliest slot still bounds a two-account host", map[string]ProvidersRecord{
			"node-1": node1,
			"node-2": arec(fresh, "codex", slots(aslotR("c2", "acct-a", SlotWalled, old, near), aslotR("c3", "acct-b", SlotWalled, old, now.Add(72*time.Hour)))),
		}, "node-2", ptime(now.Add(72 * time.Hour)), "all 2 slots unusable (walled 2, stale 0, not logged in 0); until from newer reading of account acct-a on node-1"},
		{"a newer earlier reset never shortens one slot while another extends", map[string]ProvidersRecord{
			"node-1": node1,
			"node-3": arec(fresh, "codex", slots(aslotR("c4", "acct-b", SlotWalled, now.Add(-time.Hour), now.Add(60*time.Hour)))),
			"node-2": arec(fresh, "codex", slots(aslotR("c2", "acct-a", SlotWalled, old, near), aslotR("c3", "acct-b", SlotWalled, old, now.Add(72*time.Hour)))),
		}, "node-2", ptime(now.Add(72 * time.Hour)), "all 2 slots unusable (walled 2, stale 0, not logged in 0); until from newer reading of account acct-a on node-1"},
		{"an account-less slot keeps the host on its own", map[string]ProvidersRecord{
			"node-1": node1,
			"node-2": arec(fresh, "codex", slots(aslotR("c2", "acct-a", SlotWalled, old, near), aslotR("c3", "", SlotWalled, old, far))),
		}, "node-2", &near, "all 2 slots unusable (walled 2, stale 0, not logged in 0)"},
	}
	for _, c := range cases {
		j := overlay(t, c.recs, c.hid, now)
		if j.State != ProviderWalled || j.Reason != c.wantReason {
			t.Errorf("%s: got %s %q, want walled %q", c.name, j.State, j.Reason, c.wantReason)
		}
		switch {
		case c.wantUntil == nil && j.Until != nil:
			t.Errorf("%s: until %v, want nil", c.name, j.Until)
		case c.wantUntil != nil && (j.Until == nil || j.Until.Unix() != c.wantUntil.Unix()):
			t.Errorf("%s: until %v, want %v", c.name, j.Until, c.wantUntil.UTC())
		}
	}
}

// An account is judged per provider: a claude wall never reaches codex.
func TestJudgeAccountsAreScopedByProvider(t *testing.T) {
	recs := map[string]ProvidersRecord{
		"node-1": arec(pt0, "claude", slots(aslot("c1", "acct-a", SlotWalled, pt0))),
	}
	if st := JudgeAccounts(recs, pt0)["codex"]["acct-a"]; st.State != "" {
		t.Fatalf("codex judged from a claude reading: %+v", st)
	}
}

func TestJudgeAccountsResetEpoch(t *testing.T) {
	r := i64(pt0.Add(time.Hour).Unix())
	w := aslot("c1", "acct-a", SlotWalled, pt0)
	w.ResetEpoch = r
	st := JudgeAccounts(map[string]ProvidersRecord{"node-1": arec(pt0, "codex", slots(w))}, pt0)["codex"]["acct-a"]
	if st.State != ProviderWalled || st.ResetEpoch == nil || *st.ResetEpoch != *r {
		t.Fatalf("slot reset: %+v", st)
	}
	// A null-reset handoff makes the end unknown even beside a handoff with one.
	hs := ProviderRecord{Handoffs: []ProviderHandoff{
		{ID: "h1", Account: "acct-a", ObservedAt: pt0, ResetEpoch: r},
		{ID: "h2", Account: "acct-a", ObservedAt: pt0},
	}}
	st = JudgeAccounts(map[string]ProvidersRecord{"node-1": arec(pt0, "codex", hs)}, pt0)["codex"]["acct-a"]
	if st.State != ProviderWalled || st.ResetEpoch != nil || st.Source != "handoff" {
		t.Fatalf("null handoff: %+v", st)
	}
}

func overlay(t *testing.T, recs map[string]ProvidersRecord, hid string, now time.Time) ProviderJudgment {
	t.Helper()
	var pr *ProviderRecord
	if r, ok := recs[hid]; ok {
		p := r.Providers["codex"]
		pr = &p
	}
	return OverlayAccounts(JudgeProvider(pr, now), pr, JudgeAccounts(recs, now)["codex"])
}

func TestOverlayAccounts(t *testing.T) {
	now := pt0
	sec := func(n int) time.Time { return now.Add(-time.Duration(n) * time.Second) }
	old := now.Add(-time.Hour)
	reset := i64(now.Add(2 * time.Hour).Unix())
	walledReading := aslot("c1", "acct-a", SlotWalled, sec(10))
	walledReading.ResetEpoch = reset
	cases := []struct {
		name       string
		recs       map[string]ProvidersRecord
		hid        string
		want       string
		wantReason string
		wantUntil  bool
	}{
		{"all-account host unknown becomes ok from a fresh ok elsewhere", map[string]ProvidersRecord{
			"node-6": arec(old, "codex", slots(aslot("c1", "acct-a", SlotOK, old))), // report stale 1h: unknown on its own
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(10)))),
		}, "node-6", ProviderOK, "account acct-a ok on node-1", false},
		{"ok host is walled by a newer foreign WALLED", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(60)))),
			"node-2": arec(sec(5), "codex", slots(walledReading)),
		}, "node-1", ProviderWalled, "account acct-a walled on node-2", true},
		{"host with an account-less slot is never overlaid (unknown stays)", map[string]ProvidersRecord{
			"node-6": arec(old, "codex", slots(aslot("c1", "acct-a", SlotOK, old), aslot("c2", "", SlotOK, old))),
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(10)))),
		}, "node-6", ProviderUnknown, "report stale 1h0m0s", false},
		{"host with an account-less slot is never walled by the account", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(60)), aslot("c2", "", SlotOK, sec(60)))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotWalled, sec(10)))),
		}, "node-1", ProviderOK, "2 of 2 slots ok", false},
		{"per-host walled stays walled with its own reason", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotWalled, sec(10)))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(1)))),
		}, "node-1", ProviderWalled, "all 1 slots unusable (walled 1, stale 0, not logged in 0)", false},
		{"one carried account ok keeps the host out of the wall", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(60)), aslot("c2", "acct-b", SlotOK, sec(60)))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotWalled, sec(10)))),
		}, "node-1", ProviderOK, "2 of 2 slots ok", false},
		{"unknown host with a walled account only is walled", map[string]ProvidersRecord{
			"node-6": arec(old, "codex", slots(aslot("c1", "acct-a", SlotOK, old))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotWalled, sec(10)))),
		}, "node-6", ProviderWalled, "account acct-a walled on node-2", false},
		{"no account anywhere: unchanged", map[string]ProvidersRecord{
			"node-6": arec(old, "codex", slots(aslot("c1", "", SlotOK, old))),
		}, "node-6", ProviderUnknown, "report stale 1h0m0s", false},
		{"host never reported: unchanged", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(10)))),
		}, "node-9", ProviderUnknown, "no report", false},
		{"ok host stays ok with its own reason", map[string]ProvidersRecord{
			"node-1": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(10)))),
			"node-2": arec(sec(5), "codex", slots(aslot("c1", "acct-a", SlotOK, sec(2)))),
		}, "node-1", ProviderOK, "1 of 1 slots ok", false},
	}
	for _, c := range cases {
		j := overlay(t, c.recs, c.hid, now)
		if j.State != c.want || j.Reason != c.wantReason {
			t.Errorf("%s: got %s %q, want %s %q", c.name, j.State, j.Reason, c.want, c.wantReason)
		}
		if (j.Until != nil) != c.wantUntil {
			t.Errorf("%s: until=%v, want set=%v", c.name, j.Until, c.wantUntil)
		}
		if j.State == ProviderWalled && j.Since == nil {
			t.Errorf("%s: walled without since", c.name)
		}
		if c.wantUntil && j.Until != nil && j.Until.Unix() != *reset {
			t.Errorf("%s: until %v, want reset %d", c.name, j.Until, *reset)
		}
	}
}

func TestOverlayNilAccountsChangesNothing(t *testing.T) {
	pr := slots(aslot("c1", "acct-a", SlotOK, pt0))
	pr.ReceivedAt = pt0.Add(-time.Hour)
	j := JudgeProvider(&pr, pt0)
	if got := OverlayAccounts(j, &pr, nil); got != j {
		t.Fatalf("nil accounts changed %+v to %+v", j, got)
	}
}

func TestValidateAccountLabel(t *testing.T) {
	mk := func(slotAcct, handoffAcct string) ProvidersBody {
		return report(pt0, "codex", ProviderBlock{
			Slots:    []ProviderSlot{aslot("c1", slotAcct, SlotOK, pt0)},
			Handoffs: []ProviderHandoff{{ID: "h1", Account: handoffAcct, ObservedAt: pt0}},
		})
	}
	good := []string{"", "a", "codex-pro.1_x", "0abc", strings.Repeat("a", 64)}
	for _, a := range good {
		if err := mk(a, a).Validate("node-2", pt0); err != nil {
			t.Errorf("account %q refused: %v", a, err)
		}
	}
	bad := []string{"me@example.com", "@", "Upper", "-lead", ".lead", "a b", "a/b", strings.Repeat("a", 65), "é"}
	for _, a := range bad {
		for which, b := range map[string]ProvidersBody{"slot": mk(a, ""), "handoff": mk("", a)} {
			err := b.Validate("node-2", pt0)
			if err == nil {
				t.Errorf("%s account %q accepted", which, a)
				continue
			}
			if strings.Contains(err.Error(), "example.com") {
				t.Errorf("%s: error echoes the value: %v", which, err)
			}
		}
	}
}

// The account rides the stored record unchanged: MergeProviders copies slots
// and handoffs whole, and an absent account stays absent.
func TestAccountRoundTripsThroughStoredJSON(t *testing.T) {
	rec := MergeProviders(nil, report(pt0, "codex", ProviderBlock{
		Slots:    []ProviderSlot{aslot("c1", "acct-a", SlotOK, pt0), aslot("c2", "", SlotOK, pt0)},
		Handoffs: []ProviderHandoff{{ID: "h1", Account: "acct-a", ObservedAt: pt0}},
	}), pt0)
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var back ProvidersRecord
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	pr := back.Providers["codex"]
	if pr.Slots[0].Account != "acct-a" || pr.Slots[1].Account != "" || pr.Handoffs[0].Account != "acct-a" {
		t.Fatalf("round trip lost an account: %+v", pr)
	}
	// An account-less slot stores no account key at all (a record written
	// before and one written now read the same).
	if n := strings.Count(string(b), `"account"`); n != 2 {
		t.Fatalf("stored JSON carries %d account keys, want 2: %s", n, b)
	}
}

func TestMergeKeepsAccount(t *testing.T) {
	body := report(pt0, "codex", ProviderBlock{
		Slots:    []ProviderSlot{aslot("c1", "acct-a", SlotWalled, pt0)},
		Handoffs: []ProviderHandoff{{ID: "h1", Account: "acct-a", ObservedAt: pt0}},
	})
	rec := MergeProviders(nil, body, pt0)
	pr := rec.Providers["codex"]
	if pr.Slots[0].Account != "acct-a" || pr.Handoffs[0].Account != "acct-a" {
		t.Fatalf("account lost in merge: %+v", pr)
	}
}
