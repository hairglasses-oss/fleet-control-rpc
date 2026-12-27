package api

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

// reconcileAfter launches one bound placement on a real store, posts a final
// provider report and returns the reconcile document.
func reconcileAfter(t *testing.T, provider, slot, native, query string) map[string]any {
	t.Helper()
	return reconcileReport(t, true, provider, slot, native, query)
}

func reconcileReport(t *testing.T, final bool, provider, slot, native, query string) map[string]any {
	t.Helper()
	ctx := context.Background()
	r, st := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	binding := accounting.Binding{Provider: provider, AccountSlot: slot, SessionID: "native-1"}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["spend_binding"] = binding })); w.Code != 201 {
		t.Fatalf("launch %d %s", w.Code, w.Body.String())
	}
	ps, _ := st.Placements(ctx, nil, 10)
	now := t0.Add(2 * time.Hour)
	r.srv.Now = func() time.Time { return now }
	report := accounting.Report{Final: final, Binding: binding, PlacementID: ps[0].PlacementID, ObservedAt: now, Native: json.RawMessage(native)}
	if w := r.do("POST", "/v1/hosts/node-2/spend", addrNode2, report); w.Code != 204 {
		t.Fatalf("spend %d %s", w.Code, w.Body.String())
	}
	return getDoc(t, r, "/v1/accounting/reconcile"+query, addrMobile, 200)
}

func gateOf(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	if doc["schema"] != SchemaSpendReconcile || doc["price_version"] != accounting.PriceVersion || doc["tolerance"] != 0.05 {
		t.Fatalf("doc header %v", doc)
	}
	return doc["gate"].(map[string]any)
}

const claudeOpus = `"modelUsage":{"claude-opus-5-5":{"inputTokens":1000,"outputTokens":2000,"cacheReadInputTokens":100000,
 "cacheCreationInputTokens":15000,"cacheCreationEphemeral5mInputTokens":10000,"cacheCreationEphemeral1hInputTokens":5000,"costBasis":"list"}}`

func TestSpendReconcileGate(t *testing.T) {
	pass := reconcileAfter(t, "claude", "acct-01", `{"type":"result","session_id":"native-1","total_cost_usd":0.155,`+claudeOpus+`}`, "")
	g := gateOf(t, pass)
	if g["verdict"] != GatePass || g["checked"] != 1.0 || g["within"] != 1.0 {
		t.Fatalf("pass gate %v", g)
	}
	row := pass["rows"].([]any)[0].(map[string]any)
	if math.Abs(row["check_usd"].(float64)-0.154) > 1e-12 || row["check_basis"] != accounting.BasisRecomputed || row["verdict"] != accounting.VerdictWithin {
		t.Fatalf("pass row %v", row)
	}

	fail := gateOf(t, reconcileAfter(t, "claude", "acct-01", `{"type":"result","session_id":"native-1","total_cost_usd":0.5,`+claudeOpus+`}`, ""))
	if fail["verdict"] != GateFail || fail["outside"] != 1.0 {
		t.Fatalf("fail gate %v", fail)
	}

	codex := reconcileAfter(t, "codex-1", "codex-acct-01", `{"threadUsage":{"threadId":"native-1","estimatedUsageUsdMicros":2500000}}`, "")
	cg := gateOf(t, codex)
	if cg["verdict"] != GateUnknown || cg["checked"] != 0.0 || cg["readings"] != 1.0 ||
		cg["unchecked_by_basis"].(map[string]any)[accounting.BasisProviderOnly] != 1.0 {
		t.Fatalf("codex gate %v", cg)
	}
	if len(codex["rows"].([]any)) != 0 || codex["rows_omitted"] != 1.0 {
		t.Fatalf("unchecked row shown without all=true: %v", codex["rows"])
	}
	all := reconcileAfter(t, "codex-1", "codex-acct-01", `{"threadUsage":{"threadId":"native-1","estimatedUsageUsdMicros":2500000}}`, "?all=true")
	if rows := all["rows"].([]any); len(rows) != 1 || rows[0].(map[string]any)["verdict"] != accounting.VerdictUnchecked {
		t.Fatalf("all=true rows %v", rows)
	}

	noBreak := gateOf(t, reconcileAfter(t, "claude", "acct-01", `{"type":"result","session_id":"native-1","total_cost_usd":2.5}`, ""))
	if noBreak["verdict"] != GateUnknown || noBreak["unchecked_by_basis"].(map[string]any)[accounting.BasisNoBreakdown] != 1.0 {
		t.Fatalf("no-breakdown gate %v", noBreak)
	}

	// A running (non-final) reading is not a session total: the gate ignores it.
	running := gateOf(t, reconcileReport(t, false, "claude", "acct-01", `{"type":"result","session_id":"native-1","total_cost_usd":0.5,`+claudeOpus+`}`, ""))
	if running["verdict"] != GateUnknown || running["readings"] != 0.0 {
		t.Fatalf("non-final reading counted %v", running)
	}

	other := gateOf(t, reconcileAfter(t, "claude", "acct-01", `{"type":"result","session_id":"native-1","total_cost_usd":0.155,`+claudeOpus+`}`, "?provider=codex-1"))
	if other["verdict"] != GateUnknown || other["readings"] != 0.0 {
		t.Fatalf("provider filter %v", other)
	}
}

func TestSpendReconcileParams(t *testing.T) {
	r, _ := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	for _, q := range []string{"?window=91d", "?window=0h", "?window=x", "?provider=bedrock", "?all=maybe", "?hid=node-1"} {
		getDoc(t, r, "/v1/accounting/reconcile"+q, addrMobile, 400)
	}
	empty := gateOf(t, getDoc(t, r, "/v1/accounting/reconcile?window=90d", addrMobile, 200))
	if empty["verdict"] != GateUnknown || empty["readings"] != 0.0 {
		t.Fatalf("empty gate %v", empty)
	}
}
