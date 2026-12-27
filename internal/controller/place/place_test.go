package place

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var t0 = time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)

func okReceipt(hid string) Receipt {
	return Receipt{Host: hid, Verdict: "PASS", OK: true, VerifiedAt: t0.Add(-time.Hour)}
}

func ptr(t time.Time) *time.Time { return &t }

func lbl(axis, value string) model.Label {
	return model.Label{Axis: axis, Value: value, ObservedAt: t0.Add(-10 * time.Second)}
}

// snapOf is an eligible ag-class host: active, verified, agent-host, fresh
// labels and heartbeat, two free seats.
func snapOf(hid string) model.HostSnapshot {
	return model.HostSnapshot{
		Host: model.Host{
			Hid: hid, Tag: model.TagAgentHost, State: model.HostActive,
			VerifiedAt: ptr(t0.Add(-time.Hour)), LastHeartbeat: ptr(t0.Add(-5 * time.Second)),
		},
		Labels: map[string]model.Label{
			"cpu": lbl("cpu", "perf"), "mem": lbl("mem", "xl"), "gpu": lbl("gpu", "cuda:12"),
			"host": lbl("host", "alwayson"), "net": lbl("net", "lan"), "st": lbl("st", "st.local,st.home,st.obj"),
		},
		Load1: 2, NProc: 16, SeatsTotal: 4, SeatsFree: 2,
	}
}

func TestMatchClass(t *testing.T) {
	tests := []struct {
		axis, want, have string
		ok               bool
		detail           string
	}{
		{"cpu", "perf", "perf", true, ""},
		{"cpu", "perf", "std", false, "have std"},
		{"mem", "xl", "xl", true, ""},
		{"host", "alwayson", "mobile", false, "have mobile"},
		{"net", "direct", "direct", true, ""},
		{"net", "lan", "unknown:probe failed", false, "unknown"},
		{"cpu", "unknown:x", "unknown:x", false, "unknown"},
		{"st", "st.local", "st.local,st.obj", true, ""},
		{"st", "st.local,st.obj", "st.local,st.obj,st.home", true, ""},
		{"st", "st.obj, st.local", "st.local, st.obj", true, ""},
		{"st", "st.local,st.shared", "st.local,st.obj", false, "missing st.shared"},
		{"st", "st.shared,st.nas", "st.local", false, "missing st.shared,st.nas"},
		{"st", "st.local", "unknown:mount unreadable", false, "unknown"},
		{"st", "", "st.local", true, ""},
		{"st", "st.local", "", false, "missing st.local"},
		{"st", "st.local", "home,local,obj", true, ""},
		{"st", "local,obj", "st.local,st.home,st.obj", true, ""},
		{"st", "st.nas", "home,local,obj", false, "missing st.nas"},
		{"gpu", "none", "none", true, ""},
		{"gpu", "none", "cuda:12", false, "have cuda:12"},
		{"gpu", "cuda", "cuda:8", true, ""},
		{"gpu", "cuda", "none", false, "have none"},
		{"gpu", "cuda:>=10", "cuda:12", true, ""},
		{"gpu", "cuda:>=10", "cuda:10", true, ""},
		{"gpu", "cuda:>=10", "cuda:8", false, "have cuda:8, want at least 10"},
		{"gpu", "cuda:>=10", "none", false, "have none"},
		{"gpu", "cuda:>=10", "unknown:nvidia-smi failed", false, "unknown"},
		{"gpu", "cuda:12", "cuda:12", true, ""},
		{"gpu", "cuda:12", "cuda:24", false, "have cuda:24"},
		{"gpu", "cuda:>=x", "cuda:12", false, "malformed gpu class"},
		{"gpu", "cuda:>=", "cuda:12", false, "malformed gpu class"},
		{"gpu", "cuda:abc", "cuda:12", false, "malformed gpu class"},
		{"gpu", "cuda:>=10", "cuda:big", false, "malformed gpu class"},
		{"gpu", "cuda:>=10", "cuda", false, "malformed gpu class"},
		{"gpu", "rtx", "cuda:12", false, "malformed gpu class"},
		{"cpu", "std+", "perf", true, ""},
		{"cpu", "std+", "std", true, ""},
		{"cpu", "std+", "low", false, "have low"},
		{"mem", "m+", "xl", true, ""},
		{"mem", "l+", "m", false, "have m"},
		{"net", "direct", "lan", true, ""},
		{"net", "direct+", "lan", true, ""},
		{"net", "lan", "direct", false, "have direct"},
		{"disk", "x", "x", false, "unknown axis"},
	}
	for _, tc := range tests {
		ok, detail := MatchClass(tc.axis, tc.want, tc.have)
		if ok != tc.ok || detail != tc.detail {
			t.Errorf("MatchClass(%q,%q,%q) = %v,%q; want %v,%q", tc.axis, tc.want, tc.have, ok, detail, tc.ok, tc.detail)
		}
	}
}

func TestEligibleReasons(t *testing.T) {
	bad := Receipt{Reason: "receipt verdict MISMATCH exit 1"}
	tests := []struct {
		name    string
		mutate  func(s *model.HostSnapshot)
		req     model.Request
		rc      Receipt
		reasons []string // exact, in order; nil = eligible
	}{
		{"eligible", func(s *model.HostSnapshot) {}, model.Request{}, okReceipt("h"), nil},
		{"state draining", func(s *model.HostSnapshot) { s.Host.State = model.HostDraining }, model.Request{}, okReceipt("h"), []string{"state draining"}},
		{"state unverified", func(s *model.HostSnapshot) { s.Host.State = model.HostUnverified }, model.Request{}, okReceipt("h"), []string{"state unverified"}},
		{"verified_at nil", func(s *model.HostSnapshot) { s.Host.VerifiedAt = nil }, model.Request{}, okReceipt("h"), []string{"unverified"}},
		{"receipt bad", func(s *model.HostSnapshot) {}, model.Request{}, bad, []string{"receipt verdict MISMATCH exit 1"}},
		{"receipt bad no reason", func(s *model.HostSnapshot) {}, model.Request{}, Receipt{}, []string{"receipt not ok"}},
		{"unverified and receipt bad", func(s *model.HostSnapshot) { s.Host.VerifiedAt = nil }, model.Request{}, bad, []string{"unverified", "receipt verdict MISMATCH exit 1"}},
		{"tag mobile", func(s *model.HostSnapshot) { s.Host.Tag = model.TagMobile }, model.Request{}, okReceipt("h"), []string{"tag mobile"}},
		{"tag svc", func(s *model.HostSnapshot) { s.Host.Tag = model.TagSvc }, model.Request{}, okReceipt("h"), []string{"tag svc"}},
		{"required label missing", func(s *model.HostSnapshot) { delete(s.Labels, "gpu") }, model.Request{Classes: map[string]string{"gpu": "cuda"}}, okReceipt("h"), []string{"label gpu missing"}},
		{"unrequested label missing is fine", func(s *model.HostSnapshot) { delete(s.Labels, "gpu") }, model.Request{Classes: map[string]string{"cpu": "perf"}}, okReceipt("h"), nil},
		{"label stale", func(s *model.HostSnapshot) {
			l := s.Labels["net"]
			l.ObservedAt = t0.Add(-model.LabelsFreshFor - 30*time.Second)
			s.Labels["net"] = l
		}, model.Request{}, okReceipt("h"), []string{"labels stale 3m30s"}},
		{"label exactly fresh limit", func(s *model.HostSnapshot) {
			l := s.Labels["net"]
			l.ObservedAt = t0.Add(-model.LabelsFreshFor)
			s.Labels["net"] = l
		}, model.Request{}, okReceipt("h"), nil},
		{"stale reports oldest", func(s *model.HostSnapshot) {
			a, b := s.Labels["cpu"], s.Labels["st"]
			a.ObservedAt = t0.Add(-5 * time.Minute)
			b.ObservedAt = t0.Add(-10 * time.Minute)
			s.Labels["cpu"], s.Labels["st"] = a, b
		}, model.Request{}, okReceipt("h"), []string{"labels stale 10m0s"}},
		{"heartbeat nil", func(s *model.HostSnapshot) { s.Host.LastHeartbeat = nil }, model.Request{}, okReceipt("h"), []string{"heartbeat stale"}},
		{"heartbeat old", func(s *model.HostSnapshot) { s.Host.LastHeartbeat = ptr(t0.Add(-model.LeaseTTL - time.Second)) }, model.Request{}, okReceipt("h"), []string{"heartbeat stale"}},
		{"heartbeat at ttl", func(s *model.HostSnapshot) { s.Host.LastHeartbeat = ptr(t0.Add(-model.LeaseTTL)) }, model.Request{}, okReceipt("h"), nil},
		{"class cpu not met", func(s *model.HostSnapshot) {}, model.Request{Classes: map[string]string{"cpu": "std"}}, okReceipt("h"), []string{"class cpu=std not met (have perf)"}},
		{"class gpu threshold", func(s *model.HostSnapshot) {}, model.Request{Classes: map[string]string{"gpu": "cuda:>=24"}}, okReceipt("h"), []string{"class gpu=cuda:>=24 not met (have cuda:12, want at least 24)"}},
		{"class unknown label", func(s *model.HostSnapshot) { s.Labels["gpu"] = lbl("gpu", "unknown:nvidia-smi timeout") }, model.Request{Classes: map[string]string{"gpu": "cuda"}}, okReceipt("h"), []string{"class gpu=cuda not met (unknown)"}},
		{"class st subset", func(s *model.HostSnapshot) {}, model.Request{Classes: map[string]string{"st": "st.local,st.shared"}}, okReceipt("h"), []string{"class st=st.local,st.shared not met (missing st.shared)"}},
		{"class unknown axis", func(s *model.HostSnapshot) {}, model.Request{Classes: map[string]string{"disk": "big"}}, okReceipt("h"), []string{"class disk=big not met (unknown axis)"}},
		{"classes all met", func(s *model.HostSnapshot) {}, model.Request{Classes: map[string]string{"cpu": "perf", "mem": "xl", "gpu": "cuda:>=10", "host": "alwayson", "net": "lan", "st": "st.obj"}}, okReceipt("h"), nil},
		{"no free seat", func(s *model.HostSnapshot) { s.SeatsFree = 0 }, model.Request{}, okReceipt("h"), []string{"no free seat"}},
		{"negative seats", func(s *model.HostSnapshot) { s.SeatsFree = -1 }, model.Request{}, okReceipt("h"), []string{"no free seat"}},
		{"prefer other hid is not a rejection", func(s *model.HostSnapshot) {}, model.Request{PreferHid: "elsewhere"}, okReceipt("h"), nil},
		{"all failing reasons in order", func(s *model.HostSnapshot) {
			s.Host.State = model.HostOffline
			s.Host.VerifiedAt = nil
			s.Host.Tag = model.TagMobile
			delete(s.Labels, "mem")
			l := s.Labels["cpu"]
			l.ObservedAt = t0.Add(-time.Hour)
			s.Labels["cpu"] = l
			s.Host.LastHeartbeat = nil
			s.SeatsFree = 0
		}, model.Request{Classes: map[string]string{"cpu": "std", "mem": "xl"}}, bad, []string{
			"state offline", "unverified", "receipt verdict MISMATCH exit 1", "tag mobile",
			"label mem missing", "labels stale 1h0m0s", "heartbeat stale",
			"class cpu=std not met (have perf)", "no free seat",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := snapOf("h")
			tc.mutate(&s)
			c := Eligible(s, tc.req, t0, tc.rc)
			if c.Hid != "h" || c.SeatsFree != s.SeatsFree || c.Load1 != s.Load1 || c.NProc != s.NProc {
				t.Fatalf("candidate fields wrong: %+v", c)
			}
			if tc.reasons == nil {
				if !c.Eligible || len(c.Reasons) != 0 {
					t.Fatalf("want eligible, got %+v", c)
				}
				return
			}
			if c.Eligible || !reflect.DeepEqual(c.Reasons, tc.reasons) {
				t.Fatalf("eligible=%v reasons=%q\nwant %q", c.Eligible, c.Reasons, tc.reasons)
			}
		})
	}
}

func TestEligibleAlwaysOn(t *testing.T) {
	s := snapOf("h")
	if !Eligible(s, model.Request{}, t0, okReceipt("h")).AlwaysOn {
		t.Fatal("host=alwayson label should set AlwaysOn")
	}
	s.Labels["host"] = lbl("host", "mobile")
	if Eligible(s, model.Request{}, t0, okReceipt("h")).AlwaysOn {
		t.Fatal("host=mobile must not be AlwaysOn")
	}
	s.Labels["host"] = lbl("host", "unknown:no uptime data")
	if Eligible(s, model.Request{}, t0, okReceipt("h")).AlwaysOn {
		t.Fatal("unknown host label must not be AlwaysOn")
	}
	delete(s.Labels, "host")
	if Eligible(s, model.Request{}, t0, okReceipt("h")).AlwaysOn {
		t.Fatal("absent host label must not be AlwaysOn")
	}
}

func cand(hid string, seats int, load float64, nproc int, always bool) model.Candidate {
	return model.Candidate{Hid: hid, Eligible: true, SeatsFree: seats, Load1: load, NProc: nproc, AlwaysOn: always}
}

func hids(cs []model.Candidate) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Hid)
	}
	return strings.Join(out, ",")
}

func TestRank(t *testing.T) {
	long := model.LongRunPrefersOn + time.Minute
	tests := []struct {
		name  string
		cands []model.Candidate
		req   model.Request
		want  string
	}{
		{"empty", nil, model.Request{}, ""},
		{"ineligible dropped", []model.Candidate{{Hid: "x", Eligible: false, SeatsFree: 9}, cand("a", 1, 0, 8, false)}, model.Request{}, "a"},
		{"seats desc", []model.Candidate{cand("a", 1, 0, 8, false), cand("b", 3, 9, 8, false), cand("c", 2, 0, 8, false)}, model.Request{}, "b,c,a"},
		{"load ratio asc", []model.Candidate{cand("a", 2, 8, 8, false), cand("b", 2, 4, 16, false), cand("c", 2, 6, 8, false)}, model.Request{}, "b,c,a"},
		{"ratio not raw load", []model.Candidate{cand("a", 2, 6, 32, false), cand("b", 2, 2, 4, false)}, model.Request{}, "a,b"},
		{"nproc zero is infinite", []model.Candidate{cand("a", 2, 0, 0, false), cand("b", 2, 100, 4, false)}, model.Request{}, "b,a"},
		{"hid tiebreak", []model.Candidate{cand("c", 2, 1, 4, false), cand("a", 2, 1, 4, false), cand("b", 2, 1, 4, false)}, model.Request{}, "a,b,c"},
		{"nproc zero both then hid", []model.Candidate{cand("b", 2, 1, 0, false), cand("a", 2, 5, 0, false)}, model.Request{}, "a,b"},
		{"alwayson ignored for short", []model.Candidate{cand("a", 1, 0, 8, false), cand("b", 3, 0, 8, true)}, model.Request{DurationEst: model.LongRunPrefersOn}, "b,a"},
		{"alwayson ignored short2", []model.Candidate{cand("a", 3, 0, 8, false), cand("b", 1, 0, 8, true)}, model.Request{DurationEst: model.LongRunPrefersOn}, "a,b"},
		{"alwayson first for long", []model.Candidate{cand("a", 3, 0, 8, false), cand("b", 1, 9, 8, true)}, model.Request{DurationEst: long}, "b,a"},
		{"alwayson then seats", []model.Candidate{cand("a", 1, 0, 8, true), cand("b", 3, 0, 8, true), cand("c", 5, 0, 8, false)}, model.Request{DurationEst: long}, "b,a,c"},
		{"prefer hid beats all", []model.Candidate{cand("a", 5, 0, 8, true), cand("z", 1, 99, 4, false)}, model.Request{PreferHid: "z", DurationEst: long}, "z,a"},
		{"prefer hid ineligible is absent", []model.Candidate{cand("a", 1, 0, 8, false), {Hid: "z", SeatsFree: 9}}, model.Request{PreferHid: "z"}, "a"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := append([]model.Candidate(nil), tc.cands...)
			got := Rank(tc.cands, tc.req)
			if hids(got) != tc.want {
				t.Fatalf("Rank = %q, want %q", hids(got), tc.want)
			}
			if !reflect.DeepEqual(in, tc.cands) {
				t.Fatal("Rank modified its input")
			}
		})
	}
}

func TestRankIsStableForEqualCandidates(t *testing.T) {
	a, b := cand("same", 1, 1, 4, false), cand("same", 1, 1, 4, false)
	b.Load1 = 1 // identical sort keys, distinguishable by an unused field
	b.Reasons = []string{"second"}
	got := Rank([]model.Candidate{a, b}, model.Request{})
	if len(got) != 2 || len(got[0].Reasons) != 0 || len(got[1].Reasons) != 1 {
		t.Fatalf("equal keys reordered: %+v", got)
	}
}

func TestDecideThreeHosts(t *testing.T) {
	good := snapOf("node-1") // eligible, 2 seats, load 2/16
	busy := snapOf("node-2") // eligible, 1 seat
	busy.SeatsFree = 1
	bad := snapOf("node-3") // not verified, mobile tag, no seat, heartbeat gone
	bad.Host.Tag = model.TagMobile
	bad.Host.LastHeartbeat = nil
	bad.SeatsFree = 0
	receipts := map[string]Receipt{
		"node-1": okReceipt("node-1"), "node-2": okReceipt("node-2"),
		"node-3": {Host: "node-3", Reason: "receipt verdict MISMATCH exit 1"},
	}
	rf := func(hid string) Receipt { return receipts[hid] }

	d := Decide([]model.HostSnapshot{bad, busy, good}, model.Request{Classes: map[string]string{"cpu": "perf"}}, t0, rf)
	if d.Chosen != "node-1" || !d.At.Equal(t0) {
		t.Fatalf("chosen=%q at=%v", d.Chosen, d.At)
	}
	if d.Reason != "rank: seats_free desc, load1/nproc asc, hid" {
		t.Fatalf("reason = %q", d.Reason)
	}
	if hids(d.Candidates) != "node-3,node-2,node-1" {
		t.Fatalf("candidates not in input order: %s", hids(d.Candidates))
	}
	wantBad := []string{"receipt verdict MISMATCH exit 1", "tag mobile", "heartbeat stale", "no free seat"}
	if d.Candidates[0].Eligible || !reflect.DeepEqual(d.Candidates[0].Reasons, wantBad) {
		t.Fatalf("node-3 = %+v, want reasons %q", d.Candidates[0], wantBad)
	}
	if !d.Candidates[1].Eligible || !d.Candidates[2].Eligible {
		t.Fatalf("node-2/node-1 should be eligible: %+v", d.Candidates)
	}
}

func TestDecideReasons(t *testing.T) {
	a, b := snapOf("a"), snapOf("b")
	rf := func(hid string) Receipt { return okReceipt(hid) }

	t.Run("none eligible", func(t *testing.T) {
		d := Decide([]model.HostSnapshot{a, b}, model.Request{Classes: map[string]string{"cpu": "low"}}, t0, rf)
		if d.Chosen != "" || d.Reason != "no eligible host" || len(d.Candidates) != 2 {
			t.Fatalf("%+v", d)
		}
		for _, c := range d.Candidates {
			if c.Eligible || len(c.Reasons) != 1 {
				t.Fatalf("expected one recorded rejection each: %+v", c)
			}
		}
	})
	t.Run("no snapshots", func(t *testing.T) {
		d := Decide(nil, model.Request{}, t0, rf)
		if d.Chosen != "" || d.Reason != "no eligible host" || d.Candidates == nil || len(d.Candidates) != 0 {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("nil receipt func", func(t *testing.T) {
		d := Decide([]model.HostSnapshot{a}, model.Request{}, t0, nil)
		if d.Chosen != "" || !reflect.DeepEqual(d.Candidates[0].Reasons, []string{"receipt missing"}) {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("long run prefers alwayson", func(t *testing.T) {
		mob := snapOf("a")
		mob.Labels["host"] = lbl("host", "mobile")
		mob.SeatsFree = 5
		d := Decide([]model.HostSnapshot{mob, b}, model.Request{DurationEst: model.LongRunPrefersOn + time.Second}, t0, rf)
		if d.Chosen != "b" || d.Reason != "rank: seats_free desc, load1/nproc asc, hid prefer alwayson" {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("prefer hid chose", func(t *testing.T) {
		big := snapOf("a")
		big.SeatsFree = 4
		d := Decide([]model.HostSnapshot{big, b}, model.Request{PreferHid: "b"}, t0, rf)
		if d.Chosen != "b" || d.Reason != "rank: seats_free desc, load1/nproc asc, hid prefer hid b" {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("prefer hid ineligible falls back", func(t *testing.T) {
		gone := snapOf("b")
		gone.SeatsFree = 0
		d := Decide([]model.HostSnapshot{a, gone}, model.Request{PreferHid: "b"}, t0, rf)
		if d.Chosen != "a" || d.Reason != "rank: seats_free desc, load1/nproc asc, hid" {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("both suffixes", func(t *testing.T) {
		d := Decide([]model.HostSnapshot{a, b}, model.Request{PreferHid: "b", DurationEst: 5 * time.Hour}, t0, rf)
		if d.Chosen != "b" || d.Reason != "rank: seats_free desc, load1/nproc asc, hid prefer alwayson prefer hid b" {
			t.Fatalf("%+v", d)
		}
	})
}
