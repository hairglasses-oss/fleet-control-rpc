package place

import (
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestCandidateCause: Cause names the first failing check in check order,
// and is empty for an eligible candidate.
func TestCandidateCause(t *testing.T) {
	bad := Receipt{Reason: "verify MISMATCH"}
	for _, tc := range []struct {
		name string
		snap func() model.HostSnapshot
		rc   func(hid string) Receipt
		want string
	}{
		{"eligible", func() model.HostSnapshot { return snapOf("node-9") }, okReceipt, ""},
		{"excluded beats receipt", func() model.HostSnapshot { return snapOf("laptop-1") }, func(string) Receipt { return bad }, "excluded"},
		{"receipt", func() model.HostSnapshot { return snapOf("node-9") }, func(string) Receipt { return bad }, "receipt"},
		{"state beats receipt", func() model.HostSnapshot {
			s := snapOf("node-9")
			s.Host.State = model.HostDraining
			return s
		}, func(string) Receipt { return bad }, "state"},
		{"seats", func() model.HostSnapshot {
			s := snapOf("node-9")
			s.SeatsFree = 0
			return s
		}, okReceipt, "seats"},
	} {
		s := tc.snap()
		c := Eligible(s, model.Request{}, t0, tc.rc(s.Host.Hid))
		if c.Cause != tc.want || c.Eligible != (tc.want == "") {
			t.Errorf("%s: cause %q eligible %v reasons %v; want cause %q", tc.name, c.Cause, c.Eligible, c.Reasons, tc.want)
		}
	}
}
