package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// adviseOut2 reads the row fields.
type adviseOut2 struct {
	Pick   *string `json:"pick"`
	Limits struct {
		Margin     float64 `json:"margin"`
		MinStableS *int    `json:"min_stable_s"`
	} `json:"limits"`
	Rows []struct {
		Hid                    string        `json:"hid"`
		Verdict                string        `json:"verdict"`
		Reasons                []string      `json:"reasons"`
		StableForS             *int64        `json:"stable_for_s"`
		HeldByMargin           bool          `json:"held_by_margin"`
		Reserved               int           `json:"reserved"`
		Reservations           []reservation `json:"reservations"`
		PerCPUWithReservations *float64      `json:"per_cpu_with_reservations"`
	} `json:"rows"`
}

func getAdvise2(t *testing.T, r *rig, query string) adviseOut2 {
	t.Helper()
	w := r.do("GET", "/v1/advise"+query, addrMobile, nil)
	if w.Code != 200 {
		t.Fatalf("code %d body %s", w.Code, w.Body.String())
	}
	var out adviseOut2
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	return out
}

func rowOf2(t *testing.T, out adviseOut2, hid string) int {
	t.Helper()
	for i, row := range out.Rows {
		if row.Hid == hid {
			return i
		}
	}
	t.Fatalf("no row for %s", hid)
	return -1
}

// hbAt is a heartbeat reading load1 on nproc CPUs with cpu PSI avg60 psi.
func hbAt(load float64, nproc int, psi float64) agent.Heartbeat {
	return agent.Heartbeat{Load1: load, NProc: nproc, Pressure: &agent.Pressure{CPUSomeAvg60: &psi}}
}

func smp(at time.Time, perCPU, psi *float64) loadSample {
	return loadSample{At: at, PerCPU: perCPU, PSI60: psi}
}

func TestQuietStateSchmitt(t *testing.T) {
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	h := []loadSample{
		smp(at(0), apf(2.5), apf(10)),  // over load: not quiet
		smp(at(10), apf(1.0), apf(20)), // under both: quiet since 10
		smp(at(20), apf(1.0), apf(26)), // over the limit, under limit*1.1 (27.5): held
		smp(at(30), apf(2.1), apf(20)), // load 2.1 < 2.2: held
	}
	if q, since := quietState(h, 2.0, 25, 0.1); !q || !since.Equal(at(10)) {
		t.Fatalf("quiet %v since %v, want true since +10s", q, since)
	}
	if q, _ := quietState(h, 2.0, 25, 0); q {
		t.Fatal("margin 0 must leave quiet on the first reading at the limit")
	}
	out := append(append([]loadSample(nil), h...), smp(at(40), apf(1), apf(28))) // over limit*1.1 (27.5): leaves
	if q, _ := quietState(out, 2.0, 25, 0.1); q {
		t.Fatal("a reading at limit*(1+margin) must end the quiet run")
	}
	back := append(append([]loadSample(nil), out...), smp(at(50), apf(1), apf(24)))
	if q, since := quietState(back, 2.0, 25, 0.1); !q || !since.Equal(at(50)) {
		t.Fatalf("re-entry: quiet %v since %v, want since +50s", q, since)
	}
	reset := append(append([]loadSample(nil), h...), smp(at(40), nil, apf(5)), smp(at(50), apf(1), apf(26)))
	if q, _ := quietState(reset, 2.0, 25, 0.1); q {
		t.Fatal("an unread value must reset the run; a later reading over the limit cannot re-enter")
	}
}

func TestAdviseMemoryRecordPrunes(t *testing.T) {
	var m adviseMemory
	for i := 0; i < 100; i++ {
		m.record("node-2", hbAt(4, 8, 5), t0.Add(time.Duration(i)*time.Second))
	}
	if n := len(m.history("node-2", t0.Add(99*time.Second))); n != maxSamples {
		t.Fatalf("kept %d samples, want the newest %d", n, maxSamples)
	}
	if n := len(m.history("node-2", t0.Add(99*time.Second+sampleWindow+time.Second))); n != 0 {
		t.Fatalf("kept %d samples past the window", n)
	}
	m.record("node-3", agent.Heartbeat{Load1: 4, NProc: 0}, t0)
	if h := m.history("node-3", t0); len(h) != 1 || h[0].PerCPU != nil || h[0].PSI60 != nil {
		t.Fatalf("unread values must be nil: %+v", h)
	}
	bad := -3.0
	m.record("node-4", agent.Heartbeat{Load1: 4, NProc: 8, Pressure: &agent.Pressure{CPUSomeAvg60: &bad}}, t0)
	if h := m.history("node-4", t0); h[0].PSI60 != nil {
		t.Fatal("an out-of-range psi must be dropped")
	}
}

func TestHeartbeatFeedsAdviseHistory(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.renew = model.RenewResult{Hid: "node-2", At: t0}
	hb := hbAt(8, 8, 12)
	hb.Schema, hb.Hid, hb.At = agent.SchemaHeartbeat, "node-2", t0
	if w := r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		t.Fatalf("code %d %q", w.Code, w.Body.String())
	}
	h := r.srv.adv.history("node-2", t0)
	if len(h) != 1 || h[0].PerCPU == nil || *h[0].PerCPU != 1.0 || h[0].PSI60 == nil || *h[0].PSI60 != 12 {
		t.Fatalf("history %+v", h)
	}
}

func TestAdviseHysteresisAndStability(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	// node-2 reads psi 26 now (over 25); it read quiet five minutes ago.
	// node-7 reads the same, with no history. node-6 has been over all along.
	// node-3 is quiet now and 300 s back; its history ends long before its heartbeat.
	r.store.snaps = []model.HostSnapshot{
		adviseHost("node-2", 8, 8, apf(26), 5*time.Second),
		adviseHost("node-7", 8, 8, apf(26), 5*time.Second),
		adviseHost("node-6", 8, 8, apf(26), 5*time.Second),
		adviseHost("node-3", 4, 8, apf(5), 5*time.Second),
	}
	m := &r.srv.adv
	m.record("node-2", hbAt(8, 8, 20), t0.Add(-300*time.Second))
	m.record("node-2", hbAt(8, 8, 26), t0.Add(-5*time.Second))
	m.record("node-6", hbAt(8, 8, 30), t0.Add(-300*time.Second))
	m.record("node-6", hbAt(8, 8, 26), t0.Add(-5*time.Second))
	m.record("node-3", hbAt(4, 8, 5), t0.Add(-600*time.Second))

	out := getAdvise2(t, r, "")
	if out.Limits.Margin != 0.1 || out.Limits.MinStableS != nil {
		t.Fatalf("limits %+v", out.Limits)
	}
	node2 := out.Rows[rowOf2(t, out, "node-2")]
	if node2.Verdict != "eligible" || !node2.HeldByMargin || node2.StableForS == nil || *node2.StableForS != 300 {
		t.Fatalf("node-2 %+v, want eligible, held by margin, stable 300 s", node2)
	}
	node7 := out.Rows[rowOf2(t, out, "node-7")]
	if node7.Verdict != "ineligible" || node7.StableForS != nil || strings.Join(node7.Reasons, ";") != "cpu some avg60 26.0 >= 25.0" {
		t.Fatalf("node-7 %+v, want the raw reading without history", node7)
	}
	node6 := out.Rows[rowOf2(t, out, "node-6")]
	if node6.Verdict != "ineligible" || node6.StableForS == nil || *node6.StableForS != 0 || node6.HeldByMargin {
		t.Fatalf("node-6 %+v, want ineligible, stable 0", node6)
	}
	node3 := out.Rows[rowOf2(t, out, "node-3")]
	if node3.Verdict != "eligible" || node3.StableForS != nil {
		t.Fatalf("node-3 %+v: history that does not end at the heartbeat must not be used", node3)
	}
	if out.Pick == nil || *out.Pick != "node-3" {
		t.Fatalf("pick %v, want node-3", out.Pick)
	}

	// margin=0 turns the hold off.
	out = getAdvise2(t, r, "?margin=0")
	if row := out.Rows[rowOf2(t, out, "node-2")]; row.Verdict != "ineligible" || strings.Join(row.Reasons, ";") != "cpu some avg60 26.0 >= 25.0" {
		t.Fatalf("margin 0: node-2 %+v", row)
	}
	// min_stable_s: node-2 has been quiet 300 s.
	out = getAdvise2(t, r, "?min_stable_s=600")
	if row := out.Rows[rowOf2(t, out, "node-2")]; row.Verdict != "ineligible" || strings.Join(row.Reasons, ";") != "quiet for 300s < 600s" {
		t.Fatalf("min_stable_s 600: node-2 %+v", row)
	}
	if row := out.Rows[rowOf2(t, out, "node-3")]; row.Verdict != "unknown" || strings.Join(row.Reasons, ";") != "no load history yet for min_stable_s" {
		t.Fatalf("min_stable_s without history: node-3 %+v", row)
	}
	if out.Pick != nil {
		t.Fatalf("pick %v, want null", *out.Pick)
	}
	out = getAdvise2(t, r, "?min_stable_s=200")
	if out.Pick == nil || *out.Pick != "node-2" {
		t.Fatalf("min_stable_s 200: pick %v, want node-2", out.Pick)
	}
}

func TestAdviseHysteresisBadParameters(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	for _, q := range []string{"?margin=-0.1", "?margin=2", "?margin=x", "?margin=NaN", "?min_stable_s=-1", "?min_stable_s=1201", "?min_stable_s=1.5"} {
		if w := r.do("GET", "/v1/advise"+q, addrMobile, nil); w.Code != 400 {
			t.Errorf("%s: code %d, want 400", q, w.Code)
		}
	}
}

type reserveReply struct {
	Schema        string      `json:"schema"`
	Hid           string      `json:"hid"`
	Reservation   reservation `json:"reservation"`
	ReservedTotal int         `json:"reserved_total"`
}

func reserve(t *testing.T, r *rig, hid string, body any, want int) reserveReply {
	t.Helper()
	w := r.do("POST", "/v1/hosts/"+hid+"/reserve", addrNode1, body)
	if w.Code != want {
		t.Fatalf("reserve %s %v: code %d, want %d: %s", hid, body, w.Code, want, w.Body.String())
	}
	var out reserveReply
	if want == 201 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestReservationsShapeAdvice(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.store.snaps = []model.HostSnapshot{
		adviseHost("node-2", 8, 8, apf(5), 5*time.Second),   // 1.0 per cpu
		adviseHost("node-7", 8.8, 8, apf(5), 5*time.Second), // 1.1 per cpu
	}
	r.store.sessions = map[string][]model.Session{"node-2": make([]model.Session, 3)}
	if out := getAdvise2(t, r, ""); out.Pick == nil || *out.Pick != "node-2" {
		t.Fatalf("pick %v, want node-2 before any reservation", out.Pick)
	}
	got := reserve(t, r, "node-2", map[string]any{"holder": "offhost lane probe", "ttl_s": 60, "weight": 2}, 201)
	if got.Schema != SchemaReservation || got.ReservedTotal != 2 || !strings.HasPrefix(got.Reservation.ID, "rsv-") ||
		got.Reservation.By == "" || !got.Reservation.ExpiresAt.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("reply %+v", got)
	}
	out := getAdvise2(t, r, "")
	row := out.Rows[rowOf2(t, out, "node-2")]
	if row.Reserved != 2 || len(row.Reservations) != 1 || row.PerCPUWithReservations == nil || *row.PerCPUWithReservations != 1.25 {
		t.Fatalf("node-2 %+v", row)
	}
	if out.Pick == nil || *out.Pick != "node-7" {
		t.Fatalf("pick %v, want node-7: node-2 ranks on 1.25 with its reservation", out.Pick)
	}
	out = getAdvise2(t, r, "?max_load_per_cpu=1.2")
	if row := out.Rows[rowOf2(t, out, "node-2")]; row.Verdict != "ineligible" || strings.Join(row.Reasons, ";") != "load per cpu with 2 reserved 1.25 >= 1.20" {
		t.Fatalf("node-2 %+v", row)
	}
	out = getAdvise2(t, r, "?max_sessions=5")
	if row := out.Rows[rowOf2(t, out, "node-2")]; row.Verdict != "ineligible" || strings.Join(row.Reasons, ";") != "live sessions 3 + 2 reserved >= 5" {
		t.Fatalf("node-2 %+v", row)
	}

	// Release, then a second release of the same id is 404.
	if w := r.do("DELETE", "/v1/hosts/node-2/reserve/"+got.Reservation.ID, addrNode1, nil); w.Code != 200 {
		t.Fatalf("release code %d %s", w.Code, w.Body.String())
	}
	if w := r.do("DELETE", "/v1/hosts/node-2/reserve/"+got.Reservation.ID, addrNode1, nil); w.Code != 404 {
		t.Fatalf("second release code %d", w.Code)
	}
	if out := getAdvise2(t, r, ""); out.Pick == nil || *out.Pick != "node-2" {
		t.Fatalf("pick %v after release, want node-2", out.Pick)
	}

	// Expiry: a reservation stops counting at its ttl.
	reserve(t, r, "node-2", map[string]any{"holder": "x", "ttl_s": 30}, 201)
	r.srv.Now = func() time.Time { return t0.Add(29 * time.Second) }
	out = getAdvise2(t, r, "")
	if row := out.Rows[rowOf2(t, out, "node-2")]; row.Reserved != 1 {
		t.Fatalf("reservation gone before its ttl: %+v", row)
	}
	r.srv.Now = func() time.Time { return t0.Add(30 * time.Second) }
	out = getAdvise2(t, r, "")
	if row := out.Rows[rowOf2(t, out, "node-2")]; row.Reserved != 0 || row.Reservations == nil || len(row.Reservations) != 0 || row.PerCPUWithReservations != nil {
		t.Fatalf("node-2 after expiry %+v", row)
	}
}

func TestReserveRefusals(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	reserve(t, r, "node-2", map[string]any{"holder": ""}, 400)
	reserve(t, r, "node-2", map[string]any{"holder": "  "}, 400)
	reserve(t, r, "node-2", map[string]any{"holder": "a\x01b"}, 400)
	reserve(t, r, "node-2", map[string]any{"holder": strings.Repeat("h", 121)}, 400)
	reserve(t, r, "node-2", map[string]any{"holder": "h", "ttl_s": 29}, 400)
	reserve(t, r, "node-2", map[string]any{"holder": "h", "ttl_s": 901}, 400)
	reserve(t, r, "node-2", map[string]any{"holder": "h", "weight": 0}, 400)
	reserve(t, r, "node-2", map[string]any{"holder": "h", "weight": 9}, 400)
	reserve(t, r, "nope", map[string]any{"holder": "h"}, 404)
	if w := r.do("POST", "/v1/hosts/node-2/reserve", addrMobile, map[string]any{"holder": "h"}); w.Code != 403 {
		t.Fatalf("mobile reserve code %d, want 403", w.Code)
	}
	if w := r.do("POST", "/v1/hosts/node-2/reserve", addrNobody, map[string]any{"holder": "h"}); w.Code < 400 {
		t.Fatalf("unknown node reserve code %d", w.Code)
	}
	if w := r.do("DELETE", "/v1/hosts/node-2/reserve/rsv-x", addrMobile, nil); w.Code != 403 {
		t.Fatalf("mobile release code %d, want 403", w.Code)
	}
	for i := 0; i < maxReservePer; i++ {
		reserve(t, r, "node-2", map[string]any{"holder": "h"}, 201)
	}
	reserve(t, r, "node-2", map[string]any{"holder": "h"}, 429)
	if len(r.srv.adv.reserved("node-2", t0)) != maxReservePer {
		t.Fatal("a refused reservation must not be stored")
	}
}
