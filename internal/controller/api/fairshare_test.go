package api

import (
	"reflect"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func qp(id, holder string, waited time.Duration, attempts int) model.Placement {
	return model.Placement{
		PlacementID: id, State: model.PlQueued, Request: model.Request{Holder: holder},
		Queue: &model.QueueBlock{EnqueuedAt: t0.Add(-waited), Attempts: attempts},
	}
}

func ids(ps []model.Placement) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.PlacementID
	}
	return out
}

// TestSortQueueCandidatesFairShare: a light requester goes ahead of a heavy
// one that waited longer; the wait-age bonus lets a moderately heavy one that
// waited long enough go first; the bonus is capped; with fair share off (or
// equal scores) the order is the age order.
func TestSortQueueCandidatesFairShare(t *testing.T) {
	usage := map[string]float64{"h/heavy": 10, "h/mid": 1}
	base := []model.Placement{
		qp("p-heavy", "h/heavy", 2*time.Hour, 0),    // score 10-2 = 8
		qp("p-light", "h/light", 10*time.Minute, 0), // score 0-1/6
		qp("p-mid", "h/mid", 3*time.Hour, 0),        // score 1-3 = -2
	}
	c := append([]model.Placement(nil), base...)
	sortQueueCandidates(c, usage, true, t0)
	if got, want := ids(c), []string{"p-mid", "p-light", "p-heavy"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fair order %v, want %v", got, want)
	}
	c = append([]model.Placement(nil), base...)
	sortQueueCandidates(c, usage, false, t0)
	if got, want := ids(c), []string{"p-mid", "p-heavy", "p-light"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("age order %v, want %v", got, want)
	}
	// Cap: 20 h of waiting buys only 8 seat-hours, so heavy (10) still loses
	// to a fresh light request.
	c = []model.Placement{qp("p-heavy", "h/heavy", 20*time.Hour, 0), qp("p-light", "h/light", 0, 0)}
	sortQueueCandidates(c, usage, true, t0)
	if got := ids(c); got[0] != "p-light" {
		t.Fatalf("capped bonus order %v", got)
	}
	// Equal scores fall back to the age order.
	c = []model.Placement{qp("p-b", "h/x", time.Hour, 0), qp("p-a", "h/y", time.Hour, 0)}
	sortQueueCandidates(c, map[string]float64{"h/x": 0, "h/y": 0}, true, t0)
	if got, want := ids(c), []string{"p-a", "p-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tie order %v, want %v", got, want)
	}
	// Past the cap both score -8; effective age (attempts count) decides, not
	// enqueued_at: p-x enqueued later but lost 10 attempts (+5 min).
	c = []model.Placement{qp("p-y", "h/y", 9*time.Hour+time.Minute, 0), qp("p-x", "h/x", 9*time.Hour, 10)}
	sortQueueCandidates(c, map[string]float64{}, true, t0)
	if got, want := ids(c), []string{"p-x", "p-y"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("capped tie order %v, want %v", got, want)
	}
}

// TestFairShareUsageFallbacks: fair share is off under QueueAgeOnly and for a
// store without holder usage.
func TestFairShareUsageFallbacks(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	if _, ok := r.srv.fairShareUsage(t.Context(), t0); ok {
		t.Fatal("fake store has no HolderRuns, yet fair share was on")
	}
	r2, _ := realStoreRig(t, &fakeLauncher{})
	if _, ok := r2.srv.fairShareUsage(t.Context(), t0); !ok {
		t.Fatal("real store: fair share off")
	}
	r2.srv.QueueAgeOnly = true
	if _, ok := r2.srv.fairShareUsage(t.Context(), t0); ok {
		t.Fatal("QueueAgeOnly: fair share on")
	}
}

// TestFairShareRouteRealStore: a launched placement's holder shows up on GET
// /v1/fairshare with about one seat-hour after an hour, and the read is
// shaped as documented.
func TestFairShareRouteRealStore(t *testing.T) {
	r, _ := realStoreRig(t, &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}})
	clock := t0
	r.srv.Now = func() time.Time { return clock }
	if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != 201 {
		t.Fatalf("run: %d %s", w.Code, w.Body.String())
	}
	clock = t0.Add(time.Hour)
	doc := getDoc(t, r, "/v1/fairshare", addrMobile, 200)
	if doc["schema"] != SchemaFairShare || doc["enabled"] != true || doc["half_life_h"] != 24.0 || doc["age_bonus_cap_seat_hours"] != model.FairShareAgeBonusCap {
		t.Fatalf("header: %v", doc)
	}
	hs, _ := doc["holders"].([]any)
	if len(hs) != 1 {
		t.Fatalf("holders %v", doc["holders"])
	}
	h := hs[0].(map[string]any)
	if h["holder"] != "studio-host/api-worker" {
		t.Errorf("holder %v", h["holder"])
	}
	if v, _ := h["seat_hours"].(float64); v < 0.98 || v > 1.0 {
		t.Errorf("seat_hours %v, want about 0.986", h["seat_hours"])
	}
	if w := r.do("GET", "/v1/fairshare?x=1", addrMobile, nil); w.Code != 400 {
		t.Errorf("unknown param: %d", w.Code)
	}
}

// TestQueuePassFairShareRealStore: with one seat, a light holder's newer
// queued request launches ahead of an older one from a holder that used the
// seat for three hours (RunQueuePass consults fair share).
func TestQueuePassFairShareRealStore(t *testing.T) {
	r := newQRig(t)
	r.host("node-1", 1)
	holder := func(h string) func(m map[string]any) { return func(m map[string]any) { m["holder"] = "x/" + h } }
	code, hist := r.post(holder("heavy"))
	if code != 201 {
		t.Fatalf("history run: %d %v", code, hist)
	}
	r.advance(3 * time.Hour)
	r.free(idOf(hist))
	r.pl.deny = func(req model.Request) bool { return true }
	_, x := r.post(withWait(86400, holder("heavy")))
	r.advance(30 * time.Second)
	_, y := r.post(withWait(86400, holder("light")))
	for _, id := range []string{idOf(x), idOf(y)} {
		q := *r.get(id).Queue
		q.NextAttemptAt = t0
		if err := r.st.UpdateQueue(t.Context(), id, q.Attempts, q, nil); err != nil {
			t.Fatal(err)
		}
	}
	r.pl.deny = nil
	before := len(r.l.ids())
	r.pass()
	got := r.l.ids()[before:]
	if !reflect.DeepEqual(got, []string{idOf(y)}) {
		t.Fatalf("one seat: launched %v, want the light holder's %s (heavy's older %s waits)", got, idOf(y), idOf(x))
	}
}
