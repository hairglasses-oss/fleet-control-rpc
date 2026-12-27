package model

import (
	"reflect"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// TestOpSAReasonsMatchProbe: the controller's vocabulary copy is the probe's.
func TestOpSAReasonsMatchProbe(t *testing.T) {
	if !reflect.DeepEqual(OpSAReasons, probe.OpSAReasons) {
		t.Fatalf("model %v\nprobe %v", OpSAReasons, probe.OpSAReasons)
	}
	if probe.ToolYes != ToolYes || probe.ToolNo != ToolNo || probe.ToolUnknown != ToolUnknown {
		t.Fatal("tri-state values differ")
	}
}

func TestParseToolCapsOpSA(t *testing.T) {
	at := time.Date(2026, 11, 13, 19, 0, 0, 0, time.UTC)
	cases := []struct {
		facts      map[string]string
		ready, why string
	}{
		{map[string]string{"secret.op_sa.ready": "yes"}, ToolYes, ""},
		{map[string]string{"secret.op_sa.ready": "yes", "secret.op_sa.reason": "no-token"}, ToolYes, ""},
		{map[string]string{"secret.op_sa.ready": "no", "secret.op_sa.reason": "token-owner"}, ToolNo, "token-owner"},
		{map[string]string{"secret.op_sa.ready": "no", "secret.op_sa.reason": "bogus"}, ToolNo, "unobservable"},
		{map[string]string{"secret.op_sa.ready": "maybe"}, ToolUnknown, "unobservable"},
		{map[string]string{}, ToolUnknown, "unobservable"},
	}
	for _, c := range cases {
		got := ParseToolCaps(c.facts, at)
		if got.OpSA != c.ready || got.OpSAReason != c.why {
			t.Errorf("%v: got %s/%q want %s/%q", c.facts, got.OpSA, got.OpSAReason, c.ready, c.why)
		}
	}
}
