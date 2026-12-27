package api

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestRunScopeClaims drives write-scope claims through POST /v1/run on
// the real SQLite store: an overlapping scope from another holder is 409
// naming the holding placement; a disjoint sibling path is admitted; a
// queued request waits instead; a claim survives its placement's end for
// ScopeReleaseAfter and then frees; "/" is 400.
func TestRunScopeClaims(t *testing.T) {
	ctx := context.Background()
	r, st := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	clock := t0
	r.srv.Now = func() time.Time { return clock }
	seed := byte(0x10)
	run := func(holder string, scope []string, extra func(m map[string]any)) (int, map[string]any) {
		t.Helper()
		seed++
		r.srv.Rand = bytes.NewReader(bytes.Repeat([]byte{seed}, 4096))
		w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
			m["holder"] = "x/" + holder
			m["scope"] = scope
			if extra != nil {
				extra(m)
			}
		}))
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	idOf := func(b map[string]any) string {
		if p, ok := b["placement"].(map[string]any); ok {
			if id, _ := p["placement_id"].(string); id != "" {
				return id
			}
		}
		id, _ := b["placement_id"].(string)
		return id
	}

	codeA, bodyA := run("lane-a", []string{"/repo/example-repo/internal/controller/"}, nil)
	if codeA != 201 {
		t.Fatalf("A: %d %v", codeA, bodyA)
	}
	idA := idOf(bodyA)
	if idA == "" {
		t.Fatalf("A has no placement id: %v", bodyA)
	}

	codeB, bodyB := run("lane-b", []string{"/repo/example-repo/internal/controller/api/run.go"}, nil)
	raw, _ := json.Marshal(bodyB)
	if codeB != 409 || !strings.Contains(string(raw), "held by placement "+idA+" (holder studio-host/lane-a, RUNNING)") {
		t.Fatalf("B: %d %s", codeB, raw)
	}

	if code, body := run("lane-c", []string{"/repo/example-repo/internal/controllerx"}, nil); code != 201 {
		t.Fatalf("disjoint sibling: %d %v", code, body)
	}

	// A queued request waits on the claim instead of failing.
	codeQ, bodyQ := run("lane-q", []string{"/repo/example-repo/internal"}, func(m map[string]any) { m["max_wait_s"] = 600 })
	rawQ, _ := json.Marshal(bodyQ)
	if codeQ != 202 || !strings.Contains(string(rawQ), "held by placement "+idA) {
		t.Fatalf("queued: %d %s", codeQ, rawQ)
	}

	// A ends: its claim holds for ScopeReleaseAfter, then frees.
	code0 := 0
	if err := st.Release(ctx, idA, "exited", &code0, clock); err != nil {
		t.Fatal(err)
	}
	clock = t0.Add(model.ScopeReleaseAfter - time.Second)
	if code, body := run("lane-b", []string{"/repo/example-repo/internal/controller/api/run.go"}, nil); code != 409 {
		t.Fatalf("inside release window: %d %v", code, body)
	}
	clock = t0.Add(model.ScopeReleaseAfter + time.Second)
	if code, body := run("lane-b", []string{"/repo/example-repo/internal/controller/api/run.go"}, nil); code != 201 {
		t.Fatalf("after release window: %d %v", code, body)
	}

	if code, _ := run("lane-z", []string{"/"}, nil); code != 400 {
		t.Fatalf("root scope: %d", code)
	}
}
