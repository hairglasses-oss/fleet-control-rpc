package delivery

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var t0 = time.Date(2026, 11, 13, 19, 0, 0, 0, time.UTC)

type memStore struct {
	rows    []model.Notice
	checked map[string][3]string // msg id -> status, reason, peerAt
	marks   int
}

func (m *memStore) RecordNotice(_ context.Context, n model.Notice) error {
	m.rows = append(m.rows, n)
	return nil
}

func (m *memStore) PendingNotices(context.Context, time.Time, time.Time, int) ([]model.Notice, error) {
	return m.rows, nil
}

func (m *memStore) MarkNoticeChecked(_ context.Context, id, st, reason string, at, _ time.Time) error {
	if m.checked == nil {
		m.checked = map[string][3]string{}
	}
	m.marks++
	if st == "" {
		m.checked[id] = [3]string{}
		return nil
	}
	m.checked[id] = [3]string{st, reason, at.Format(time.RFC3339)}
	return nil
}

func (m *memStore) Notices(context.Context, time.Time, int) ([]model.Notice, error) {
	return m.rows, nil
}

func (m *memStore) NoticeCounts(context.Context, time.Time) (map[[2]string]int64, error) {
	return nil, nil
}

func TestRecordDropsRelayWithoutID(t *testing.T) {
	m := &memStore{}
	l := &Ledger{Store: m}
	l.Record(context.Background(), model.NoticeDrain, "node-1/s", "", "http://node-1:7420", "UNREACHABLE", t0)
	l.Record(context.Background(), model.NoticeDrain, "node-1/s2", "m1", "http://node-1:7420", "QUEUED", t0)
	if m.rows[0].Relay != "" || m.rows[1].Relay != "http://node-1:7420" || m.rows[1].MsgID != "m1" {
		t.Fatalf("rows %+v", m.rows)
	}
}

func TestTick(t *testing.T) {
	m := &memStore{rows: []model.Notice{
		{MsgID: "held1", Relay: "http://node-1:7420"},
		{MsgID: "nf", Relay: "http://node-1:7420"},
		{MsgID: "err", Relay: "http://node-2:7420"},
		{MsgID: "500", Relay: "http://node-2:7420"},
		{MsgID: "blank", Relay: "http://node-2:7420"},
		{MsgID: "future", Relay: "http://node-2:7420"},
		{MsgID: "evil", Relay: "file:///etc/passwd"},
	}}
	var urls []string
	l := &Ledger{Store: m, Now: func() time.Time { return t0 }, Get: func(_ context.Context, u string) (int, []byte, error) {
		urls = append(urls, u)
		switch u {
		case "http://node-1:7420/v1/status/held1":
			return 200, []byte(`{"status":"held","reason":"awaiting approval","orig_msg_id":"held1","at":"2026-11-13T18:59:30Z"}`), nil
		case "http://node-1:7420/v1/status/nf":
			return 404, []byte(`{"status":"none"}`), nil
		case "http://node-2:7420/v1/status/err":
			return 0, nil, errors.New("dial timeout")
		case "http://node-2:7420/v1/status/500":
			return 500, nil, nil
		case "http://node-2:7420/v1/status/blank":
			return 200, []byte(`{"status":"  "}`), nil
		case "http://node-2:7420/v1/status/future":
			return 200, []byte(`{"status":"refused","at":"2030-01-01T00:00:00Z"}`), nil
		}
		return 404, nil, nil
	}}
	res, err := l.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res != (TickResult{Polled: 6, Reported: 2, NoFrame: 1, Failed: 3}) {
		t.Fatalf("result %+v", res)
	}
	for _, u := range urls {
		if u == "file:///etc/passwd/v1/status/evil" {
			t.Fatal("fetched a non-http relay")
		}
	}
	if got := m.checked["held1"]; got != [3]string{"held", "awaiting approval", "2026-11-13T18:59:30Z"} {
		t.Fatalf("held1 %v", got)
	}
	if got := m.checked["future"]; got[0] != "refused" || got[2] != t0.Format(time.RFC3339) {
		t.Fatalf("a frame time ahead of now is clamped to now: %v", got)
	}
	var plain []string
	for id, c := range m.checked {
		if c == ([3]string{}) {
			plain = append(plain, id)
		}
	}
	sort.Strings(plain)
	if want := []string{"500", "blank", "err", "nf"}; !reflect.DeepEqual(plain, want) {
		t.Fatalf("checked without status %v want %v", plain, want)
	}
	if _, ok := m.checked["evil"]; ok {
		t.Fatal("non-http row was marked")
	}
}
