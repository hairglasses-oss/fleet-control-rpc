package place

import (
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestSecretReason(t *testing.T) {
	now := time.Date(2026, 11, 13, 19, 0, 0, 0, time.UTC)
	fresh := func(ready, reason string) *model.ToolCaps {
		return &model.ToolCaps{ReceivedAt: now.Add(-time.Minute), Tools: map[string]model.ToolCap{}, OpSA: ready, OpSAReason: reason}
	}
	ref := map[string]string{"TOKEN_REF": "op://Service Vault/item/field"}
	cases := []struct {
		name  string
		env   map[string]string
		tools *model.ToolCaps
		want  string
	}{
		{"no env", nil, nil, ""},
		{"plain env, no facts", map[string]string{"A": "1"}, nil, ""},
		{"refs, no facts", ref, nil, "secret facts absent"},
		{"refs, stale facts", ref, &model.ToolCaps{ReceivedAt: now.Add(-2 * model.LabelsFreshFor), OpSA: model.ToolYes}, "secret facts stale"},
		{"refs, not ready", ref, fresh(model.ToolNo, "no-token"), "op-sa not ready (have no: no-token)"},
		{"refs, unknown", ref, fresh(model.ToolUnknown, "unobservable"), "op-sa not ready (have unknown: unobservable)"},
		{"refs, ready", ref, fresh(model.ToolYes, ""), ""},
	}
	for _, c := range cases {
		snap := model.HostSnapshot{Tools: c.tools}
		req := model.Request{Schema: model.SchemaRun, Kind: "job", Cmd: []string{"make"}, Env: c.env}
		got := secretReason(snap, req, now)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
		if strings.Contains(got, "Service Vault") {
			t.Errorf("%s: reason echoes the reference: %q", c.name, got)
		}
	}
}
