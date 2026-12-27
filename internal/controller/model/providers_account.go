package model

import (
	"fmt"
	"sort"
	"time"
)

// Per-account provider judgment. Several hosts can run their Codex or
// Claude home under ONE account: a WALLED reading on any of them applies to all
// of them, and a fresh OK on any of them is evidence for all of them. A
// reporter opts in by sending the optional `account` label on a slot or a
// handoff; a report without it is judged exactly as before.
//
// Only FRESH evidence counts. STALE, NOT_LOGGED_IN and UNKNOWN slots are facts
// about one home and never set an account state.

// AccountState is the judged state of one account for one provider, with the
// reading that decided it (so a reason can name the host and time).
type AccountState struct {
	State      string // ProviderWalled, ProviderOK or ProviderUnknown
	Source     string // "handoff", "slot" or "" when unknown
	Host       string // hid of the deciding reading
	ObservedAt time.Time
	ResetEpoch *int64 // walled only; nil when the end is not known
}

type accountEvidence struct {
	// active handoffs naming the account
	hActive    int
	hNull      bool
	hLatest    int64
	hNewest    time.Time
	hNewestHid string
	// newest fresh OK or WALLED slot reading
	slot      bool
	slotState string
	slotAt    time.Time
	slotHid   string
	slotReset *int64
}

// newerReading says whether (at, state, hid) beats the held reading: a later
// observed_at wins; at equal times WALLED beats OK (the conservative read),
// then the lower hid, so the result never depends on map order.
func (e *accountEvidence) newerReading(at time.Time, state, hid string) bool {
	if !e.slot || at.After(e.slotAt) {
		return true
	}
	if at.Before(e.slotAt) {
		return false
	}
	if state != e.slotState {
		return state == SlotWalled
	}
	return hid < e.slotHid
}

// JudgeAccounts judges every account that any stored slot or handoff names,
// per provider. recs is every host's stored record by hid. It is pure.
//
//   - walled: an active handoff names the account (handoffActive, the same
//     rule JudgeProvider uses, so a null-reset handoff does not age out), or
//     the newest fresh slot reading for the account is WALLED.
//   - ok: the newest fresh slot reading is OK.
//   - unknown: otherwise.
//
// A slot reading is fresh when its block was received within ProvidersFreshFor
// of now and its observed_at is within ProvidersFreshFor of now.
func JudgeAccounts(recs map[string]ProvidersRecord, now time.Time) map[string]map[string]AccountState {
	ev := map[string]map[string]*accountEvidence{}
	get := func(prov, acct string) *accountEvidence {
		if ev[prov] == nil {
			ev[prov] = map[string]*accountEvidence{}
		}
		if ev[prov][acct] == nil {
			ev[prov][acct] = &accountEvidence{}
		}
		return ev[prov][acct]
	}
	hids := make([]string, 0, len(recs))
	for hid := range recs {
		hids = append(hids, hid)
	}
	sort.Strings(hids)
	for _, hid := range hids {
		rec := recs[hid]
		for prov, pr := range rec.Providers {
			blockFresh := now.Sub(pr.ReceivedAt) <= ProvidersFreshFor
			for _, h := range pr.Handoffs {
				if h.Account == "" {
					continue
				}
				e := get(prov, h.Account)
				if !handoffActive(h, pr.LastOKAt, now) {
					continue
				}
				e.hActive++
				if e.hNewestHid == "" || h.ObservedAt.After(e.hNewest) {
					e.hNewest, e.hNewestHid = h.ObservedAt, hid
				}
				if h.ResetEpoch == nil {
					e.hNull = true
				} else if *h.ResetEpoch > e.hLatest {
					e.hLatest = *h.ResetEpoch
				}
			}
			for _, sl := range pr.Slots {
				if sl.Account == "" {
					continue
				}
				e := get(prov, sl.Account)
				if !blockFresh {
					continue
				}
				if sl.State != SlotOK && sl.State != SlotWalled {
					continue
				}
				if now.Sub(sl.ObservedAt) > ProvidersFreshFor && !wallHolds(sl, now) {
					continue
				}
				if e.newerReading(sl.ObservedAt, sl.State, hid) {
					e.slot, e.slotState, e.slotAt, e.slotHid = true, sl.State, sl.ObservedAt, hid
					e.slotReset = nil
					if sl.State == SlotWalled && sl.ResetEpoch != nil {
						r := *sl.ResetEpoch
						e.slotReset = &r
					}
				}
			}
		}
	}
	out := map[string]map[string]AccountState{}
	for prov, byAcct := range ev {
		out[prov] = map[string]AccountState{}
		for acct, e := range byAcct {
			st := AccountState{State: ProviderUnknown}
			switch {
			case e.hActive > 0:
				st = AccountState{State: ProviderWalled, Source: "handoff", Host: e.hNewestHid, ObservedAt: e.hNewest.UTC()}
				if !e.hNull && e.hLatest > 0 {
					r := e.hLatest
					st.ResetEpoch = &r
				}
			case e.slot && e.slotState == SlotWalled:
				st = AccountState{State: ProviderWalled, Source: "slot", Host: e.slotHid, ObservedAt: e.slotAt.UTC(), ResetEpoch: e.slotReset}
			case e.slot && e.slotState == SlotOK:
				st = AccountState{State: ProviderOK, Source: "slot", Host: e.slotHid, ObservedAt: e.slotAt.UTC()}
			}
			out[prov][acct] = st
		}
	}
	return out
}

// wallHolds says whether a WALLED slot reading is still evidence although its
// observed_at is older than ProvidersFreshFor: a walled Codex home writes no
// new rate-limit records, so its newest reading ages while the wall stands. The
// reporter keeps such a slot WALLED only while its reset is ahead (the harness
// PR 6486, census wall carry PR 6519), and the block itself must be fresh. A
// passed or unknown reset never holds.
func wallHolds(sl ProviderSlot, now time.Time) bool {
	return sl.State == SlotWalled && sl.ResetEpoch != nil && now.Before(time.Unix(*sl.ResetEpoch, 0))
}

// extendWalledUntil keeps a per-host walled judgment walled and only moves
// its until later: for each slot whose account has a NEWER walled reading
// (from any host) with a later reset, that reset replaces the slot's own; the
// host's until is the earliest per-slot reset, as in JudgeProvider. A slot with
// no account, an unknown end anywhere (j.Until nil, a non-WALLED slot, a nil
// reset) or a result that is not later leaves j unchanged: an older reading
// for the same account must not end a wall that a newer one says still stands.
func extendWalledUntil(j ProviderJudgment, pr *ProviderRecord, accts map[string]AccountState) ProviderJudgment {
	if j.Until == nil {
		return j
	}
	var minR int64
	from := ""
	for _, sl := range pr.Slots {
		if sl.Account == "" || sl.State != SlotWalled || sl.ResetEpoch == nil {
			return j
		}
		r := *sl.ResetEpoch
		if st, ok := accts[sl.Account]; ok && st.State == ProviderWalled && st.ResetEpoch != nil &&
			st.ObservedAt.After(sl.ObservedAt) && *st.ResetEpoch > r {
			r = *st.ResetEpoch
			if from == "" {
				from = fmt.Sprintf("account %s on %s", sl.Account, st.Host)
			}
		}
		if minR == 0 || r < minR {
			minR = r
		}
	}
	u := time.Unix(minR, 0).UTC()
	if from == "" || !u.After(*j.Until) {
		return j
	}
	j.Until = &u
	j.Reason += "; until from newer reading of " + from
	return j
}

// OverlayAccounts applies the account judgment to one host's per-host
// judgment j for one provider. accts is JudgeAccounts' map for that provider
// (nil is fine: nothing changes). It overlays only a host whose slots ALL carry
// an account; one account-less slot means the host is judged on its own.
//
//   - a per-host walled stays walled (its own evidence wins); only its until
//     can move later, from a newer walled reading of the same account
//     (extendWalledUntil).
//   - some carried account walled and none ok: walled, naming the account and
//     the host that decided it.
//   - the per-host state unknown and some carried account ok: ok.
//   - otherwise unchanged.
func OverlayAccounts(j ProviderJudgment, pr *ProviderRecord, accts map[string]AccountState) ProviderJudgment {
	if pr == nil || len(pr.Slots) == 0 || len(accts) == 0 {
		return j
	}
	if j.State == ProviderWalled {
		return extendWalledUntil(j, pr, accts)
	}
	carried := map[string]AccountState{}
	for _, sl := range pr.Slots {
		if sl.Account == "" {
			return j
		}
		if st, ok := accts[sl.Account]; ok {
			carried[sl.Account] = st
		}
	}
	names := make([]string, 0, len(carried))
	for a := range carried {
		names = append(names, a)
	}
	sort.Strings(names)
	var walled, ok string
	for _, a := range names {
		st := carried[a]
		switch st.State {
		case ProviderOK:
			if ok == "" || st.ObservedAt.After(carried[ok].ObservedAt) {
				ok = a
			}
		case ProviderWalled:
			if walled == "" || st.ObservedAt.After(carried[walled].ObservedAt) {
				walled = a
			}
		}
	}
	switch {
	case walled != "" && ok == "":
		st := carried[walled]
		since := st.ObservedAt
		out := ProviderJudgment{
			State:  ProviderWalled,
			Reason: fmt.Sprintf("account %s walled on %s", walled, st.Host),
			Since:  &since,
		}
		if st.ResetEpoch != nil {
			u := time.Unix(*st.ResetEpoch, 0).UTC()
			out.Until = &u
		}
		return out
	case j.State == ProviderUnknown && ok != "":
		return ProviderJudgment{State: ProviderOK, Reason: fmt.Sprintf("account %s ok on %s", ok, carried[ok].Host)}
	}
	return j
}
