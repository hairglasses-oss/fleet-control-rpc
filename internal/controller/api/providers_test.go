package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// provFake adds the optional provider store to the fake, over the real merge
// function so the retention rules under test are the shipped ones.
type provFake struct {
	*fakeStore
	pmu  sync.Mutex
	recs map[string]model.ProvidersRecord
	puts int
}

func (p *provFake) PutProviders(_ context.Context, hid string, body model.ProvidersBody, now time.Time) error {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	var prev *model.ProvidersRecord
	if r, ok := p.recs[hid]; ok {
		prev = &r
	}
	p.recs[hid] = model.MergeProviders(prev, body, now)
	p.puts++
	return nil
}

func (p *provFake) AllProviders(context.Context) (map[string]model.ProvidersRecord, error) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	out := map[string]model.ProvidersRecord{}
	for k, v := range p.recs {
		out[k] = v
	}
	return out, nil
}

func provRig(t *testing.T) (*rig, *provFake) {
	t.Helper()
	r := newRig(t, &fakeLauncher{})
	pf := &provFake{fakeStore: r.store, recs: map[string]model.ProvidersRecord{}}
	r.srv.Store = pf
	r.h = r.srv.Handler()
	return r, pf
}

// report stores a provider block for hid directly (the setup path; the HTTP
// route has its own tests).
func (p *provFake) report(t *testing.T, hid, provider string, at time.Time, blk model.ProviderBlock) {
	t.Helper()
	body := model.ProvidersBody{Schema: model.SchemaProviders, ObservedAt: at, Providers: map[string]model.ProviderBlock{provider: blk}}
	if err := body.Validate(hid, at); err != nil {
		t.Fatal(err)
	}
	if err := p.PutProviders(context.Background(), hid, body, at); err != nil {
		t.Fatal(err)
	}
}

func walledSlots(at time.Time) model.ProviderBlock {
	return model.ProviderBlock{Slots: []model.ProviderSlot{{Slot: "codex-acct-01", State: model.SlotWalled, ObservedAt: at}}}
}

func nullHandoffBlock(at time.Time) model.ProviderBlock {
	return model.ProviderBlock{Handoffs: []model.ProviderHandoff{{ID: "h1", Reason: "usage_limit", ObservedAt: at}}}
}

func pickOf(t *testing.T, r *rig, q string) (*string, []string) {
	t.Helper()
	out := getAdvise(t, r, q)
	var order []string
	for _, row := range out.Rows {
		order = append(order, row.Hid+":"+row.Verdict)
	}
	return out.Pick, order
}

const goodBody = `{"schema":"fleet.providers.v1","host":"node-2","observed_at":"2026-11-08T01:29:50Z","providers":{` +
	`"codex":{"slots":[{"slot":"codex-acct-01","state":"WALLED","reason":"usage_limit","reset_epoch":1794000000,"observed_at":"2026-11-08T01:29:40Z"}],` +
	`"handoffs":[{"id":"h1","reason":"usage_limit","reset_epoch":null,"observed_at":"2026-11-08T01:29:41Z"}]},` +
	`"claude":{"slots":[{"slot":"acct-04","state":"OK","reset_epoch":null,"observed_at":"2026-11-08T01:29:42Z"}],"handoffs":[]}}}`

func TestPutProvidersAndReadBack(t *testing.T) {
	r, pf := provRig(t)
	r.store.snaps = []model.HostSnapshot{adviseHost("node-2", 1, 8, apf(2), 5*time.Second)}
	r.store.snaps[0].Host.RegistryName = "studio-host-2"
	w := r.do("PUT", "/v1/hosts/node-2/providers", addrNode2, goodBody)
	if w.Code != http.StatusNoContent || pf.puts != 1 {
		t.Fatalf("put: %d %q puts=%d", w.Code, w.Body.String(), pf.puts)
	}
	check := func(name string, prov map[string]any) {
		t.Helper()
		codex, _ := prov["codex"].(map[string]any)
		claude, _ := prov["claude"].(map[string]any)
		if codex["state"] != "walled" || claude["state"] != "ok" || codex["until"] != nil || codex["since"] == nil {
			t.Errorf("%s: providers %v", name, prov)
		}
	}
	hosts := decode(t, r.do("GET", "/v1/hosts", addrMobile, nil))["hosts"].([]any)
	check("hosts", hosts[0].(map[string]any)["providers"].(map[string]any))
	fl := decode(t, r.do("GET", "/v1/fleet", addrMobile, nil))["hosts"].([]any)
	check("fleet", fl[0].(map[string]any)["providers"].(map[string]any))
	adv := decode(t, r.do("GET", "/v1/advise", addrMobile, nil))["rows"].([]any)
	check("advise", adv[0].(map[string]any)["providers"].(map[string]any))
	// The report carried no secret and the response names no slot or account.
	for _, p := range []string{"/v1/hosts", "/v1/fleet", "/v1/advise"} {
		body := r.do("GET", p, addrMobile, nil).Body.String()
		for _, leak := range []string{"codex-acct-01", "acct-04", "@"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s leaks %q", p, leak)
			}
		}
	}
}

func TestPutProvidersRefusals(t *testing.T) {
	r, pf := provRig(t)
	mut := func(f func(m map[string]any)) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(goodBody), &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		b, _ := json.Marshal(m)
		return string(b)
	}
	codexBlock := func(m map[string]any) map[string]any {
		return m["providers"].(map[string]any)["codex"].(map[string]any)
	}
	cases := map[string]string{
		"slot label with @": mut(func(m map[string]any) {
			codexBlock(m)["slots"].([]any)[0].(map[string]any)["slot"] = "me@example.com"
		}),
		"unknown provider": mut(func(m map[string]any) { m["providers"].(map[string]any)["gemini"] = map[string]any{"slots": []any{}} }),
		"unknown field": mut(func(m map[string]any) {
			codexBlock(m)["slots"].([]any)[0].(map[string]any)["email"] = "x"
		}),
		"bad schema": mut(func(m map[string]any) { m["schema"] = "fleet.providers.v2" }),
		"wrong host": mut(func(m map[string]any) { m["host"] = "node-3" }),
		"not json":   `{`,
		"trailing":   goodBody + `{}`,
	}
	for name, body := range cases {
		w := r.do("PUT", "/v1/hosts/node-2/providers", addrNode2, body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d %q, want 400", name, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "example.com") {
			t.Errorf("%s: error echoes the value: %q", name, w.Body.String())
		}
	}
	if pf.puts != 0 {
		t.Errorf("a refused body reached the store %d times", pf.puts)
	}
	// Authz: another agent host, a mobile node and an unknown hid never write.
	if w := r.do("PUT", "/v1/hosts/node-2/providers", addrNode1, goodBody); w.Code != http.StatusForbidden {
		t.Errorf("other agent host: %d", w.Code)
	}
	if w := r.do("PUT", "/v1/hosts/node-2/providers", addrMobile, goodBody); w.Code != http.StatusForbidden {
		t.Errorf("mobile node: %d", w.Code)
	}
	if w := r.do("PUT", "/v1/hosts/nope/providers", addrNode2, goodBody); w.Code != http.StatusForbidden {
		t.Errorf("unknown hid: %d", w.Code)
	}
	if pf.puts != 0 {
		t.Errorf("a refused caller reached the store")
	}
	// A store without provider support answers 501, never a silent 204.
	r2 := newRig(t, &fakeLauncher{})
	if w := r2.do("PUT", "/v1/hosts/node-2/providers", addrNode2, goodBody); w.Code != http.StatusNotImplemented {
		t.Errorf("store without support: %d", w.Code)
	}
}

func TestAdviseProviderQueryValidation(t *testing.T) {
	r, _ := provRig(t)
	r.store.snaps = adviseFleet()
	for _, q := range []string{"?provider=gemini", "?provider=", "?provider=claude&provider=codex", "?providers=codex", "?provider=CODEX"} {
		if w := r.do("GET", "/v1/advise"+q, addrMobile, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %q, want 400", q, w.Code, w.Body.String())
		}
	}
	for _, q := range []string{"?provider=codex", "?provider=claude"} {
		if w := r.do("GET", "/v1/advise"+q, addrMobile, nil); w.Code != 200 {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
}

func TestAdviseProviderWallExcludesOnlyOnRequest(t *testing.T) {
	r, pf := provRig(t)
	r.store.snaps = adviseFleet() // node-7 is the pick, node-6 next
	basePick, baseOrder := pickOf(t, r, "")
	if basePick == nil || *basePick != "node-7" {
		t.Fatalf("baseline pick %v", basePick)
	}
	pf.report(t, "node-7", "codex", t0, walledSlots(t0))
	pf.report(t, "node-7", "claude", t0, model.ProviderBlock{Slots: []model.ProviderSlot{{Slot: "acct-01", State: model.SlotOK, ObservedAt: t0}}})

	// Without the parameter: same pick, same order, with the wall report in place.
	if pick, order := pickOf(t, r, ""); pick == nil || *pick != *basePick || !reflect.DeepEqual(order, baseOrder) {
		t.Fatalf("wall report changed the default advice: %v %v vs %v %v", pick, order, basePick, baseOrder)
	}
	// provider=claude is unaffected by a codex wall.
	if pick, order := pickOf(t, r, "?provider=claude"); pick == nil || *pick != "node-7" || !reflect.DeepEqual(order, baseOrder) {
		t.Fatalf("claude query: %v %v", pick, order)
	}
	// provider=codex: the walled host is ineligible with a reason, and is never the pick.
	out := getAdvise(t, r, "?provider=codex")
	if out.Pick == nil || *out.Pick != "node-6" {
		t.Fatalf("codex pick %v, want node-6", out.Pick)
	}
	v, why := adviseRowOf(t, out, "node-7")
	if v != "ineligible" || !strings.Contains(why, "provider codex walled") {
		t.Fatalf("node-7: %s %q", v, why)
	}
	var lim struct {
		Limits struct {
			Provider string `json:"provider"`
		} `json:"limits"`
	}
	w := r.do("GET", "/v1/advise?provider=codex", addrMobile, nil)
	_ = json.Unmarshal(w.Body.Bytes(), &lim)
	if lim.Limits.Provider != "codex" {
		t.Errorf("limits.provider %q", lim.Limits.Provider)
	}
	if strings.Contains(r.do("GET", "/v1/advise", addrMobile, nil).Body.String(), `"provider":`) {
		t.Error("limits.provider must be absent without the query")
	}
	// Every eligible host walled: no pick.
	pf.report(t, "node-6", "codex", t0, nullHandoffBlock(t0))
	if pick, _ := pickOf(t, r, "?provider=codex"); pick != nil {
		t.Fatalf("both eligible hosts walled, pick %v", *pick)
	}
	if pick, _ := pickOf(t, r, ""); pick == nil || *pick != "node-7" {
		t.Fatalf("default pick after more walls: %v", pick)
	}
	// /v1/fleet's advise_pick is the no-parameter pick.
	if fl := decode(t, r.do("GET", "/v1/fleet", addrMobile, nil)); fl["advise_pick"] != "node-7" {
		t.Fatalf("fleet advise_pick %v", fl["advise_pick"])
	}
}

// unknown is not walled: a host with no report, an empty block, only-UNKNOWN
// slots or a stale report stays eligible and can be the pick.
func TestAdviseProviderUnknownStaysPickable(t *testing.T) {
	cases := map[string]func(t *testing.T, pf *provFake){
		"no report": func(*testing.T, *provFake) {},
		"empty block": func(t *testing.T, pf *provFake) {
			pf.report(t, "node-7", "codex", t0, model.ProviderBlock{})
		},
		"only UNKNOWN slots": func(t *testing.T, pf *provFake) {
			pf.report(t, "node-7", "codex", t0, model.ProviderBlock{Slots: []model.ProviderSlot{{Slot: "codex-acct-01", State: model.SlotUnknown, ObservedAt: t0}}})
		},
		"stale walled report": func(t *testing.T, pf *provFake) {
			old := t0.Add(-time.Hour)
			pf.report(t, "node-7", "codex", old, walledSlots(old))
		},
	}
	for name, setup := range cases {
		r, pf := provRig(t)
		r.store.snaps = adviseFleet()
		setup(t, pf)
		out := getAdvise(t, r, "?provider=codex")
		if out.Pick == nil || *out.Pick != "node-7" {
			t.Errorf("%s: pick %v, want node-7 (unknown must not exclude)", name, out.Pick)
		}
		if v, _ := adviseRowOf(t, out, "node-7"); v != "eligible" {
			t.Errorf("%s: node-7 verdict %s", name, v)
		}
		raw := r.do("GET", "/v1/advise?provider=codex", addrMobile, nil).Body.String()
		if !strings.Contains(raw, `"codex":{"state":"unknown"`) {
			t.Errorf("%s: row does not show unknown: %.300s", name, raw)
		}
	}
}

// A GET never writes: the fake counts every PutProviders.
func TestProviderReadsNeverWrite(t *testing.T) {
	r, pf := provRig(t)
	r.store.snaps = adviseFleet()
	pf.report(t, "node-7", "codex", t0, walledSlots(t0))
	before := pf.puts
	for _, p := range []string{"/v1/hosts", "/v1/fleet", "/v1/advise", "/v1/advise?provider=codex"} {
		if w := r.do("GET", p, addrMobile, nil); w.Code != 200 {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
	if pf.puts != before {
		t.Fatalf("a GET wrote provider state (%d -> %d)", before, pf.puts)
	}
}
