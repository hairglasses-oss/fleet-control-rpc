package api

import (
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestRunWithSecretRefsFillsToolFacts: a request with op:// env and no
// tool still gets every snapshot's tool group, which carries secret.op_sa.*;
// without it placement would read "secret facts absent" on a ready host.
func TestRunWithSecretRefsFillsToolFacts(t *testing.T) {
	l := &fakeLauncher{res: agent.LaunchResult{State: "started"}}
	r := rigWithHost(t, l, chosen("node-2"))
	facts := tcFull()
	facts["secret.op_sa.ready"] = "yes"
	r.srv.Store = &tcStore{
		fakeStore: r.store,
		facts:     map[string]map[string]string{"node-2": facts},
		at:        map[string]time.Time{"node-2": t0.Add(-time.Minute)},
	}
	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["env"] = map[string]string{"TOKEN_REF": "op://vault/item/field"}
	}))
	if w.Code >= 300 {
		t.Fatalf("code %d %s", w.Code, w.Body.String())
	}
	if s := r.placer.snaps[0]; len(s) != 1 || s[0].Tools == nil || s[0].Tools.OpSA != model.ToolYes {
		t.Fatalf("snapshot tools not filled for a request with references: %+v", s)
	}
	if strings.Contains(w.Body.String(), "op://") {
		t.Fatal("env echoed in the reply")
	}
}

func TestRunWithoutRefsOrToolSkipsToolFacts(t *testing.T) {
	r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
	r.srv.Store = &tcStore{
		fakeStore: r.store,
		facts:     map[string]map[string]string{"node-2": tcFull()},
		at:        map[string]time.Time{"node-2": t0.Add(-time.Minute)},
	}
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code >= 300 {
		t.Fatalf("code %d %s", w.Code, w.Body.String())
	}
	if s := r.placer.snaps[0]; len(s) != 1 || s[0].Tools != nil {
		t.Fatalf("tool facts read for a plain request: %+v", s[0].Tools)
	}
}

func TestToolCapsOpSAView(t *testing.T) {
	now := t0
	f := tcFull()
	if v := toolCapsOf(f, now, true, now); v.OpSA != nil {
		t.Fatalf("no op_sa facts must read null: %+v", v.OpSA)
	}
	f["secret.op_sa.ready"] = "yes"
	if v := toolCapsOf(f, now, true, now); v.OpSA == nil || v.OpSA.Ready != "yes" || v.OpSA.Reason != "" || v.Invalid != 0 {
		t.Fatalf("ready: %+v invalid=%d", v.OpSA, v.Invalid)
	}
	f["secret.op_sa.ready"], f["secret.op_sa.reason"] = "no", "token-owner"
	if v := toolCapsOf(f, now, true, now); v.OpSA.Ready != "no" || v.OpSA.Reason != "token-owner" || v.Invalid != 0 {
		t.Fatalf("not ready: %+v invalid=%d", v.OpSA, v.Invalid)
	}
	f["secret.op_sa.ready"], f["secret.op_sa.reason"] = "perhaps", "rm -rf"
	if v := toolCapsOf(f, now, true, now); v.OpSA.Ready != "unknown" || v.OpSA.Reason != "unobservable" || v.Invalid != 2 {
		t.Fatalf("bad values: %+v invalid=%d", v.OpSA, v.Invalid)
	}
}
