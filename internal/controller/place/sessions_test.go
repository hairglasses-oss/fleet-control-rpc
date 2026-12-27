package place

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func ip(n int) *int { return &n }

func TestEligibleSessionCap(t *testing.T) {
	tests := []struct {
		name     string
		perCPU   float64
		nproc    int
		live     *int
		prefer   string
		reasons  []string
		cap      int
		unknown  bool
		recorded bool
	}{
		{"cap off", 0, 8, ip(400), "", nil, 0, false, false},
		{"under the cap", 2, 8, ip(15), "", nil, 16, false, true},
		{"at the cap", 2, 8, ip(16), "", []string{"host sessions: 16 >= 16 (2 per cpu on 8 cpus)"}, 16, false, true},
		{"over the cap", 2, 8, ip(25), "", []string{"host sessions: 25 >= 16 (2 per cpu on 8 cpus)"}, 16, false, true},
		{"fractional cap rounds up", 1.5, 3, ip(4), "", nil, 5, false, true},
		{"the preferred host is exempt", 2, 8, ip(25), "h", nil, 16, false, true},
		{"preferring another host does not exempt this one", 2, 8, ip(25), "other", []string{"host sessions: 25 >= 16 (2 per cpu on 8 cpus)"}, 16, false, true},
		{"stale session list is not a rejection", 2, 8, nil, "", nil, 16, true, true},
		{"unknown nproc is not a rejection", 2, 0, ip(400), "", nil, 0, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := snapOf("h")
			s.Load1, s.NProc, s.LiveSessions = 1, tc.nproc, tc.live
			c := EligibleLimited(s, model.Request{PreferHid: tc.prefer}, t0, okReceipt("h"), exclude.Policy{}, Limits{MaxSessionsPerCPU: tc.perCPU})
			if tc.reasons == nil {
				if !c.Eligible || len(c.Reasons) != 0 || c.Cause != "" {
					t.Fatalf("want eligible, got %+v", c)
				}
			} else if c.Eligible || !reflect.DeepEqual(c.Reasons, tc.reasons) || c.Cause != "sessions" {
				t.Fatalf("eligible=%v cause=%q reasons=%q\nwant %q", c.Eligible, c.Cause, c.Reasons, tc.reasons)
			}
			if c.SessionCap != tc.cap || c.SessionsUnknown != tc.unknown || (c.LiveSessions != nil) != (tc.recorded && tc.live != nil) {
				t.Fatalf("cap %d unknown %v live %v; want cap %d unknown %v", c.SessionCap, c.SessionsUnknown, c.LiveSessions, tc.cap, tc.unknown)
			}
		})
	}
}

// With the cap off the decision record is byte-identical to DecideWith's,
// even when the snapshot carries a session count.
func TestSessionCapOffKeepsDecision(t *testing.T) {
	a, b := snapOf("node-1"), snapOf("node-6")
	a.SeatsFree, a.Load1, a.NProc, a.LiveSessions = 3, 4, 8, ip(400)
	b.SeatsFree, b.Load1, b.NProc = 1, 2, 12
	snaps := []model.HostSnapshot{a, b}
	want, _ := json.Marshal(DecideWith(snaps, model.Request{}, t0, okReceipt, exclude.Policy{}))
	got, _ := json.Marshal(DecideLimited(snaps, model.Request{}, t0, okReceipt, exclude.Policy{}, Limits{}))
	if string(got) != string(want) {
		t.Fatalf("cap off changed the decision:\n got %s\nwant %s", got, want)
	}
	// With the cap on, the host over it is skipped.
	d := DecideLimited(snaps, model.Request{}, t0, okReceipt, exclude.Policy{}, Limits{MaxSessionsPerCPU: 2})
	if d.Chosen != "node-6" {
		t.Fatalf("chosen %q, want node-6: %+v", d.Chosen, d.Candidates)
	}
}

func TestLimitsSessionCap(t *testing.T) {
	for _, tc := range []struct {
		v     float64
		nproc int
		want  int
	}{{0, 8, 0}, {-1, 8, 0}, {2, 0, 0}, {0.01, 8, 1}, {2, 8, 16}, {2.5, 3, 8}} {
		if got := (Limits{MaxSessionsPerCPU: tc.v}).SessionCap(tc.nproc); got != tc.want {
			t.Errorf("SessionCap(%v, %d) = %d, want %d", tc.v, tc.nproc, got, tc.want)
		}
	}
}
