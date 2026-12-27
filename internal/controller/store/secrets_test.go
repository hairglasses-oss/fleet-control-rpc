package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestOpSAFactsStored: secret.op_sa.* ride in the tool fact
// group the api layer parses into HostSnapshot.Tools for placement.
func TestOpSAFactsStored(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-2")
	now := time.Date(2026, 11, 13, 19, 0, 0, 0, time.UTC)
	rep := report("node-2", model.TagAgentHost, 1, now)
	rep.Report.Facts = map[string]string{
		"tool.claude.present": "yes",
		"secret.op_sa.ready":  "no", "secret.op_sa.reason": "token-mode",
		"secret.op_sa.value": "x", // not in the vocabulary
	}
	if err := s.ApplyHostReport(ctx, rep, now); err != nil {
		t.Fatal(err)
	}
	f, _, found, err := s.ToolCapsFacts(ctx, "node-2")
	if err != nil || !found || f["secret.op_sa.ready"] != "no" || f["secret.op_sa.reason"] != "token-mode" {
		t.Fatalf("op-sa facts not stored: %v %v %v", f, found, err)
	}
	if _, ok := f["secret.op_sa.value"]; ok {
		t.Fatalf("an unknown secret.* key was stored: %v", f)
	}
	// The api layer fills HostSnapshot.Tools from exactly this group.
	if tc := model.ParseToolCaps(f, now); tc.OpSA != model.ToolNo || tc.OpSAReason != "token-mode" {
		t.Fatalf("parsed op-sa %+v", tc)
	}
}
