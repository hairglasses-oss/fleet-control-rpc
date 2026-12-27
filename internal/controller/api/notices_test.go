package api

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// noticeStore adds a fixed notice ledger to the gauge rig's store.
type noticeStore struct {
	*gaugeStore
	rows   []model.Notice
	counts map[[2]string]int64
	since  time.Time
}

func (n *noticeStore) RecordNotice(context.Context, model.Notice) error { return nil }
func (n *noticeStore) PendingNotices(context.Context, time.Time, time.Time, int) ([]model.Notice, error) {
	return nil, nil
}

func (n *noticeStore) MarkNoticeChecked(context.Context, string, string, string, time.Time, time.Time) error {
	return nil
}

func (n *noticeStore) Notices(_ context.Context, since time.Time, limit int) ([]model.Notice, error) {
	n.since = since
	if limit < len(n.rows) {
		return n.rows[:limit], nil
	}
	return n.rows, nil
}

func (n *noticeStore) NoticeCounts(_ context.Context, since time.Time) (map[[2]string]int64, error) {
	n.since = since
	return n.counts, nil
}

func noticeRig(t *testing.T) (*rig, *noticeStore) {
	t.Helper()
	r := gaugeRig(t, heartbeatSnaps(), nil)
	ns := &noticeStore{
		gaugeStore: r.srv.Store.(*gaugeStore),
		rows: []model.Notice{
			{MsgID: "m2", Kind: model.NoticeCompletion, Ref: "p-2", SentAt: t0, Verdict: "QUEUED", PeerStatus: "held", State: model.NoticeReceiverReported},
			{MsgID: "m1", Kind: model.NoticeDrain, Ref: "node-1/s1", SentAt: t0, Verdict: "QUEUED", State: model.NoticeQueued},
			{Kind: model.NoticeDrain, Ref: "node-3/s9", SentAt: t0, Verdict: "UNREACHABLE", State: model.NoticeNotQueued},
		},
		counts: map[[2]string]int64{{"drain", "queued"}: 4, {"completion", "receiver_reported"}: 1},
	}
	r.srv.Store = ns
	return r, ns
}

func TestNoticeVocabulary(t *testing.T) {
	if !reflect.DeepEqual(model.NoticeKinds, []string{model.NoticeDrain, model.NoticeCompletion}) ||
		!reflect.DeepEqual(model.NoticeStates, []string{model.NoticeQueued, model.NoticeReceiverReported, model.NoticeNotQueued}) {
		t.Fatalf("model constants drifted from accounting vocabularies: %v %v", model.NoticeKinds, model.NoticeStates)
	}
	for _, c := range []struct {
		n    model.Notice
		want string
	}{
		{model.Notice{MsgID: "x", Verdict: "QUEUED"}, model.NoticeQueued},
		{model.Notice{Verdict: "QUEUED"}, model.NoticeQueued}, // no wire id: still queued, just never polled
		{model.Notice{MsgID: "x", Verdict: "REFUSED"}, model.NoticeNotQueued},
		{model.Notice{MsgID: "x", Verdict: "QUEUED", PeerStatus: "held"}, model.NoticeReceiverReported},
	} {
		if got := model.NoticeState(c.n); got != c.want {
			t.Errorf("%+v -> %s want %s", c.n, got, c.want)
		}
	}
}

func TestNoticesEndpoint(t *testing.T) {
	r, ns := noticeRig(t)
	w := r.do("GET", "/v1/notices?window=2h&limit=2", addrNode2, nil)
	if w.Code != 200 {
		t.Fatalf("code %d %s", w.Code, w.Body.String())
	}
	var doc struct {
		Schema  string         `json:"schema"`
		WindowS int64          `json:"window_s"`
		Counts  map[string]int `json:"counts"`
		Notices []model.Notice `json:"notices"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Schema != SchemaNotices || doc.WindowS != 7200 || len(doc.Notices) != 2 || !ns.since.Equal(r.srv.now().Add(-2*time.Hour)) {
		t.Fatalf("doc %+v since %v", doc, ns.since)
	}
	if want := map[string]int{"queued": 1, "receiver_reported": 1, "not_queued": 0}; !reflect.DeepEqual(doc.Counts, want) {
		t.Fatalf("counts %v want %v", doc.Counts, want)
	}
	for _, bad := range []string{"window=0s", "window=200h", "window=x", "limit=0", "limit=501"} {
		if w := r.do("GET", "/v1/notices?"+bad, addrNode2, nil); w.Code != 400 {
			t.Errorf("%s: code %d", bad, w.Code)
		}
	}
	plain := gaugeRig(t, heartbeatSnaps(), nil)
	if w := plain.do("GET", "/v1/notices", addrNode2, nil); w.Code != 501 {
		t.Errorf("store without ledger: %d", w.Code)
	}
}

func TestNoticesMetricExactLines(t *testing.T) {
	r, ns := noticeRig(t)
	body := r.do("GET", "/metrics", addrNode2, nil).Body.String()
	want := []string{
		`fleet_notices{kind="drain",state="queued"} 4`,
		`fleet_notices{kind="drain",state="receiver_reported"} 0`,
		`fleet_notices{kind="drain",state="not_queued"} 0`,
		`fleet_notices{kind="completion",state="queued"} 0`,
		`fleet_notices{kind="completion",state="receiver_reported"} 1`,
		`fleet_notices{kind="completion",state="not_queued"} 0`,
	}
	if got := metricLines(body, "fleet_notices"); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(body, "# TYPE fleet_notices gauge\n") || !ns.since.Equal(r.srv.now().Add(-accounting.NoticeGaugeWindow)) {
		t.Fatalf("type line or window wrong (since %v)", ns.since)
	}
	plain := gaugeRig(t, heartbeatSnaps(), nil).do("GET", "/metrics", addrNode2, nil).Body.String()
	if strings.Contains(plain, "fleet_notices") {
		t.Fatal("a store without the ledger must omit the family")
	}
}
