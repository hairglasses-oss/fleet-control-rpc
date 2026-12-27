package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func okSlot(label, acct string, at time.Time) model.ProviderSlot {
	return model.ProviderSlot{Slot: label, Account: acct, State: model.SlotOK, ObservedAt: at}
}

func wallSlot(label, acct string, at time.Time) model.ProviderSlot {
	return model.ProviderSlot{Slot: label, Account: acct, State: model.SlotWalled, ObservedAt: at}
}

func blk(s ...model.ProviderSlot) model.ProviderBlock { return model.ProviderBlock{Slots: s} }

// providerState reads one host's judged codex state and reason off /v1/advise.
func providerState(t *testing.T, r *rig, q, hid string) (state, reason string) {
	t.Helper()
	w := r.do("GET", "/v1/advise"+q, addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("advise%s: %d %s", q, w.Code, w.Body.String())
	}
	var out struct {
		Rows []struct {
			Hid       string `json:"hid"`
			Providers map[string]struct {
				State  string `json:"state"`
				Reason string `json:"reason"`
			} `json:"providers"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for _, row := range out.Rows {
		if row.Hid == hid {
			return row.Providers["codex"].State, row.Providers["codex"].Reason
		}
	}
	t.Fatalf("no row %s", hid)
	return "", ""
}

func TestPutProvidersAccountValidation(t *testing.T) {
	r, pf := provRig(t)
	withAccount := func(acct any) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(goodBody), &m); err != nil {
			t.Fatal(err)
		}
		sl := m["providers"].(map[string]any)["codex"].(map[string]any)["slots"].([]any)[0].(map[string]any)
		sl["account"] = acct
		b, _ := json.Marshal(m)
		return string(b)
	}
	for name, acct := range map[string]string{
		"email":      "me@example.com",
		"bare at":    "@",
		"uppercase":  "Acct",
		"leading -":  "-acct",
		"space":      "a b",
		"too long":   strings.Repeat("a", 65),
		"non-ascii":  "café",
		"slash path": "a/b",
	} {
		w := r.do("PUT", "/v1/hosts/node-2/providers", addrNode2, withAccount(acct))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %q, want 400", name, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "example.com") {
			t.Errorf("%s: error echoes the value: %q", name, w.Body.String())
		}
	}
	if pf.puts != 0 {
		t.Fatalf("a refused account reached the store %d times", pf.puts)
	}
	// A handoff account is checked the same way.
	var m map[string]any
	_ = json.Unmarshal([]byte(goodBody), &m)
	m["providers"].(map[string]any)["codex"].(map[string]any)["handoffs"].([]any)[0].(map[string]any)["account"] = "me@example.com"
	b, _ := json.Marshal(m)
	if w := r.do("PUT", "/v1/hosts/node-2/providers", addrNode2, string(b)); w.Code != http.StatusBadRequest {
		t.Errorf("handoff account with @: %d", w.Code)
	}
	// Empty and a good token are accepted; the field absent is the old body.
	for name, body := range map[string]string{"empty": withAccount(""), "token": withAccount("codex-acct.1"), "absent": goodBody} {
		if w := r.do("PUT", "/v1/hosts/node-2/providers", addrNode2, body); w.Code != http.StatusNoContent {
			t.Errorf("%s: %d %q, want 204", name, w.Code, w.Body.String())
		}
	}
	// An unknown field next to account is still refused.
	if w := r.do("PUT", "/v1/hosts/node-2/providers", addrNode2, strings.Replace(withAccount("a1"), `"account":"a1"`, `"account":"a1","email":"x"`, 1)); w.Code != http.StatusBadRequest {
		t.Errorf("unknown field beside account: %d", w.Code)
	}
}

// The Observed case: studio-host-6 read "report stale" while the
// other hosts read ok, all on one account.
func TestAccountOverlayThroughAdvise(t *testing.T) {
	r, pf := provRig(t)
	r.store.snaps = adviseFleet() // node-7 quietest eligible, node-6 next
	old := t0.Add(-time.Hour)
	pf.report(t, "node-7", "codex", old, blk(okSlot("c1", "acct-a", old)))
	pf.report(t, "node-6", "codex", t0, blk(okSlot("c1", "acct-a", t0)))

	if st, why := providerState(t, r, "?provider=codex", "node-7"); st != "ok" || why != "account acct-a ok on node-6" {
		t.Fatalf("node-7 %s %q, want ok from the account", st, why)
	}
	if st, why := providerState(t, r, "?provider=codex", "node-6"); st != "ok" || why != "1 of 1 slots ok" {
		t.Fatalf("node-6 %s %q (its own reading stays)", st, why)
	}
	// The overlay is a view on every route, not only advise.
	hosts := decode(t, r.do("GET", "/v1/hosts", addrMobile, nil))["hosts"].([]any)
	for _, h := range hosts {
		hm := h.(map[string]any)
		if hm["hid"] == "node-7" && hm["providers"].(map[string]any)["codex"].(map[string]any)["state"] != "ok" {
			t.Errorf("/v1/hosts node-7: %v", hm["providers"])
		}
	}
	// A newer WALLED on the shared account walls every host that carries it,
	// including the one that read ok itself.
	pf.report(t, "node-6", "codex", t0, blk(okSlot("c1", "acct-a", t0.Add(-30*time.Second)), wallSlot("c2", "acct-a", t0)))
	pf.report(t, "node-7", "codex", t0, blk(okSlot("c1", "acct-a", t0.Add(-time.Minute))))
	if st, why := providerState(t, r, "?provider=codex", "node-7"); st != "walled" || why != "account acct-a walled on node-6" {
		t.Fatalf("node-7 %s %q, want walled by node-6", st, why)
	}
	out := getAdvise(t, r, "?provider=codex")
	if out.Pick != nil {
		t.Fatalf("both eligible hosts share a walled account, pick %v", *out.Pick)
	}
	if v, why := adviseRowOf(t, out, "node-7"); v != "ineligible" || !strings.Contains(why, "provider codex walled: account acct-a walled on node-6") {
		t.Fatalf("node-7 %s %q", v, why)
	}
	// Without provider= nothing about the verdicts changes.
	if pick, _ := pickOf(t, r, ""); pick == nil || *pick != "node-7" {
		t.Fatalf("default pick %v, want node-7", pick)
	}
	// The label is not an address: no @ anywhere on the read routes.
	for _, p := range []string{"/v1/hosts", "/v1/fleet", "/v1/advise?provider=codex"} {
		if strings.Contains(r.do("GET", p, addrMobile, nil).Body.String(), "@") {
			t.Errorf("%s carries an @", p)
		}
	}
}

// A report with no account behaves exactly as before: a fresh ok elsewhere
// does not turn a stale host ok.
func TestAccountOverlayNeedsTheField(t *testing.T) {
	r, pf := provRig(t)
	r.store.snaps = adviseFleet()
	old := t0.Add(-time.Hour)
	pf.report(t, "node-7", "codex", old, blk(okSlot("c1", "", old)))
	pf.report(t, "node-6", "codex", t0, blk(okSlot("c1", "", t0)))
	if st, why := providerState(t, r, "?provider=codex", "node-7"); st != "unknown" || !strings.HasPrefix(why, "report stale") {
		t.Fatalf("node-7 %s %q, want unknown (no account sent)", st, why)
	}
	// A mixed host (one slot without an account) is not overlaid either.
	pf.report(t, "node-7", "codex", old, blk(okSlot("c1", "acct-a", old), okSlot("c2", "", old)))
	pf.report(t, "node-6", "codex", t0, blk(okSlot("c1", "acct-a", t0)))
	if st, _ := providerState(t, r, "?provider=codex", "node-7"); st != "unknown" {
		t.Fatalf("mixed host node-7 %s, want unknown", st)
	}
}

func adviseBody(t *testing.T, r *rig, q string) string {
	t.Helper()
	w := r.do("GET", "/v1/advise"+q, addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("%s: %d %s", q, w.Code, w.Body.String())
	}
	return w.Body.String()
}

func TestAdvisePreferKnown(t *testing.T) {
	r, pf := provRig(t)
	r.store.snaps = adviseFleet() // node-7 quieter than node-6; neither reported codex
	pf.report(t, "node-6", "codex", t0, blk(okSlot("c1", "", t0)))

	base := getAdvise(t, r, "?provider=codex")
	if base.Pick == nil || *base.Pick != "node-7" {
		t.Fatalf("without prefer_known the quieter unknown host wins: %v", base.Pick)
	}
	pk := getAdvise(t, r, "?provider=codex&prefer_known=1")
	if pk.Pick == nil || *pk.Pick != "node-6" || pk.Rows[0].Hid != "node-6" || pk.Rows[1].Hid != "node-7" {
		t.Fatalf("prefer_known pick %v rows %s %s, want node-6 then node-7", pk.Pick, pk.Rows[0].Hid, pk.Rows[1].Hid)
	}
	// It reorders only: every verdict and reason is the same.
	for i := range base.Rows {
		bv, bw := adviseRowOf(t, base, base.Rows[i].Hid)
		pv, pw := adviseRowOf(t, pk, base.Rows[i].Hid)
		if bv != pv || bw != pw {
			t.Errorf("%s changed: %s %q -> %s %q", base.Rows[i].Hid, bv, bw, pv, pw)
		}
	}
	// Rows still group eligible, unknown, ineligible.
	seen := 0
	for _, row := range pk.Rows {
		rank := map[string]int{"eligible": 0, "unknown": 1, "ineligible": 2}[row.Verdict]
		if rank < seen {
			t.Fatalf("row %s (%s) after a lower group", row.Hid, row.Verdict)
		}
		seen = rank
	}
	// Echo: present only when asked.
	if !strings.Contains(adviseBody(t, r, "?provider=codex&prefer_known=1"), `"prefer_known":true`) {
		t.Error("limits.prefer_known not echoed")
	}
	for _, q := range []string{"?provider=codex", "?provider=codex&prefer_known=0", ""} {
		if strings.Contains(adviseBody(t, r, q), "prefer_known") {
			t.Errorf("%q: prefer_known present without 1", q)
		}
	}
	// Absent and 0 are byte-identical.
	if a, b := adviseBody(t, r, "?provider=codex"), adviseBody(t, r, "?provider=codex&prefer_known=0"); a != b {
		t.Errorf("prefer_known=0 changed the body:\n%s\n%s", a, b)
	}
	if a, b := adviseBody(t, r, ""), adviseBody(t, r, "?prefer_known=0"); a != b {
		t.Errorf("prefer_known=0 without provider changed the body")
	}
	// When neither host is known, or both are, the existing ranking decides.
	r2, pf2 := provRig(t)
	r2.store.snaps = adviseFleet()
	if got := getAdvise(t, r2, "?provider=codex&prefer_known=1"); got.Pick == nil || *got.Pick != "node-7" {
		t.Fatalf("both unknown: pick %v, want node-7 (load order)", got.Pick)
	}
	pf2.report(t, "node-6", "codex", t0, blk(okSlot("c1", "", t0)))
	pf2.report(t, "node-7", "codex", t0, blk(okSlot("c1", "", t0)))
	if got := getAdvise(t, r2, "?provider=codex&prefer_known=1"); got.Pick == nil || *got.Pick != "node-7" {
		t.Fatalf("both ok: pick %v, want node-7 (load order)", got.Pick)
	}
	// A walled known-ok-elsewhere host stays ineligible; prefer_known never revives it.
	pf2.report(t, "node-6", "codex", t0, blk(wallSlot("c1", "", t0)))
	pf2.report(t, "node-7", "codex", t0, blk(wallSlot("c1", "", t0)))
	if got := getAdvise(t, r2, "?provider=codex&prefer_known=1"); got.Pick != nil {
		t.Fatalf("walled hosts picked: %v", *got.Pick)
	}
	// /v1/fleet's advise_pick uses default limits and ignores the knob.
	if fl := decode(t, r.do("GET", "/v1/fleet", addrMobile, nil)); fl["advise_pick"] != "node-7" {
		t.Fatalf("fleet advise_pick %v", fl["advise_pick"])
	}
}

func TestAdvisePreferKnownBadParameters(t *testing.T) {
	r, _ := provRig(t)
	r.store.snaps = adviseFleet()
	for _, q := range []string{
		"?prefer_known=1",
		"?prefer_known=1&provider=gemini",
		"?provider=codex&prefer_known=2",
		"?provider=codex&prefer_known=true",
		"?provider=codex&prefer_known=",
		"?provider=codex&prefer_known=1&prefer_known=1",
		"?provider=codex&prefer_known=01",
	} {
		if w := r.do("GET", "/v1/advise"+q, addrMobile, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %q, want 400", q, w.Code, w.Body.String())
		}
	}
	for _, q := range []string{"?prefer_known=0", "?provider=claude&prefer_known=1", "?provider=codex&prefer_known=0"} {
		if w := r.do("GET", "/v1/advise"+q, addrMobile, nil); w.Code != 200 {
			t.Errorf("%s: %d %q, want 200", q, w.Code, w.Body.String())
		}
	}
}
