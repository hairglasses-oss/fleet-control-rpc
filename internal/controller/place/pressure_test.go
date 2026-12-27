package place

import (
	"reflect"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func pf(v float64) *float64 { return &v }

func TestEligibleHostPressure(t *testing.T) {
	tests := []struct {
		name    string
		load    float64
		nproc   int
		psi60   *float64
		prefer  string
		reasons []string
	}{
		{"quiet", 8, 32, pf(3), "", nil},
		{"just under both limits", 63.9, 32, pf(24.9), "", nil},
		{"load at the limit", 64, 32, pf(3), "", []string{"host pressure: load per cpu 2.00 >= 2.00"}},
		{"psi at the limit", 8, 32, pf(25), "", []string{"host pressure: cpu some avg60 25.0 >= 25.0"}},
		{"both", 190, 32, pf(68.4), "", []string{"host pressure: load per cpu 5.94 >= 2.00", "host pressure: cpu some avg60 68.4 >= 25.0"}},
		{"psi not reported is not a rejection", 8, 32, nil, "", nil},
		{"nproc unknown is not a rejection here", 500, 0, nil, "", nil},
		{"the preferred host is exempt", 190, 32, pf(68.4), "h", nil},
		{"preferring another host does not exempt this one", 190, 32, pf(3), "other", []string{"host pressure: load per cpu 5.94 >= 2.00"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := snapOf("h")
			s.Load1, s.NProc, s.Pressure.CPUSomeAvg60 = tc.load, tc.nproc, tc.psi60
			c := Eligible(s, model.Request{PreferHid: tc.prefer}, t0, okReceipt("h"))
			if tc.reasons == nil {
				if !c.Eligible || len(c.Reasons) != 0 || c.Cause != "" {
					t.Fatalf("want eligible, got %+v", c)
				}
			} else if c.Eligible || !reflect.DeepEqual(c.Reasons, tc.reasons) || c.Cause != "pressure" {
				t.Fatalf("eligible=%v cause=%q reasons=%q\nwant %q", c.Eligible, c.Cause, c.Reasons, tc.reasons)
			}
			if (c.CPUSomeAvg60 == nil) != (tc.psi60 == nil) {
				t.Fatalf("candidate cpu_some_avg60 = %v, snapshot %v", c.CPUSomeAvg60, tc.psi60)
			}
		})
	}
}

// TestDecideSkipsSaturatedHost: with one saturated and one quiet host the
// quiet one is chosen even though the saturated one has more free seats.
func TestDecideSkipsSaturatedHost(t *testing.T) {
	hot, quiet := snapOf("node-1"), snapOf("node-6")
	hot.SeatsFree, hot.Load1, hot.NProc = 9, 190, 32
	quiet.SeatsFree, quiet.Load1, quiet.NProc = 1, 12, 12
	d := Decide([]model.HostSnapshot{hot, quiet}, model.Request{}, t0, okReceipt)
	if d.Chosen != "node-6" {
		t.Fatalf("chosen %q, want node-6; candidates %+v", d.Chosen, d.Candidates)
	}
	// Seat failure keeps its own cause: pressure is noted only when it is the first failing check.
	hot.SeatsFree = 0
	if c := Eligible(hot, model.Request{}, t0, okReceipt("node-1")); c.Cause != "seats" || len(c.Reasons) != 2 {
		t.Fatalf("cause %q reasons %q", c.Cause, c.Reasons)
	}
}
