package store

import (
	"context"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestNoticeLedger(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	rec := func(n model.Notice) {
		t.Helper()
		if err := s.RecordNotice(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	old := model.Notice{MsgID: "m-old", Kind: model.NoticeDrain, Ref: "node-1/s0", Relay: "http://node-1:7420", SentAt: t0.Add(-NoticeKeep - time.Hour), Verdict: "QUEUED"}
	rec(old)
	rec(model.Notice{MsgID: "m1", Kind: model.NoticeDrain, Ref: "node-1/s1", Relay: "http://node-1:7420", SentAt: t0, Verdict: "QUEUED"})
	rec(model.Notice{MsgID: "m1", Kind: model.NoticeDrain, Ref: "dup", Relay: "http://x", SentAt: t0, Verdict: "REFUSED"}) // repeat id: ignored
	rec(model.Notice{MsgID: "m2", Kind: model.NoticeCompletion, Ref: "p-2", Relay: "http://node-2:7420", SentAt: t0.Add(time.Second), Verdict: "QUEUED"})
	rec(model.Notice{Kind: model.NoticeDrain, Ref: "node-3/s9", SentAt: t0, Verdict: "UNREACHABLE"})        // never queued, no id
	rec(model.Notice{Kind: model.NoticeDrain, Ref: "node-3/s8", SentAt: t0, Verdict: "NO_SESSION"})         // a second id-less row is kept
	rec(model.Notice{MsgID: "m3", Kind: model.NoticeCompletion, Ref: "p-3", SentAt: t0, Verdict: "QUEUED"}) // no relay: never polled
	rec(model.Notice{Kind: model.NoticeDrain, Ref: "node-4/s1", SentAt: t0, Verdict: "QUEUED"})             // queued by a relay that gave no id

	all, err := s.Notices(ctx, t0.Add(-60*24*time.Hour), 100) // wide enough to see an unpruned old row
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 6 {
		t.Fatalf("rows %d, want 6 (old pruned, duplicate id ignored): %+v", len(all), all)
	}
	if all[len(all)-1].Ref != "node-1/s1" || all[len(all)-1].Verdict != "QUEUED" {
		t.Fatalf("first record must win: %+v", all[len(all)-1])
	}

	now := t0.Add(5 * time.Minute)
	pend, err := s.PendingNotices(ctx, now.Add(-time.Hour), now.Add(-time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pend) != 2 || pend[0].MsgID != "m1" || pend[1].MsgID != "m2" {
		t.Fatalf("pending %+v", pend)
	}
	if err := s.MarkNoticeChecked(ctx, "m1", "", "", time.Time{}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkNoticeChecked(ctx, "m2", "held", "awaiting user approval", now.Add(-time.Second), now); err != nil {
		t.Fatal(err)
	}
	// m1 was just checked: not due again within a minute; m2 has a frame: never again.
	if pend, _ = s.PendingNotices(ctx, now.Add(-time.Hour), now.Add(-time.Minute), 10); len(pend) != 0 {
		t.Fatalf("pending after checks %+v", pend)
	}
	later := now.Add(2 * time.Minute)
	if pend, _ = s.PendingNotices(ctx, later.Add(-time.Hour), later.Add(-time.Minute), 10); len(pend) != 1 || pend[0].MsgID != "m1" || pend[0].Checks != 1 {
		t.Fatalf("m1 due again: %+v", pend)
	}
	// Out of the poll window: never polled again.
	far := t0.Add(2 * time.Hour)
	if pend, _ = s.PendingNotices(ctx, far.Add(-time.Hour), far.Add(-time.Minute), 10); len(pend) != 0 {
		t.Fatalf("outside window %+v", pend)
	}

	counts, err := s.NoticeCounts(ctx, t0.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := map[[2]string]int64{
		{model.NoticeDrain, model.NoticeQueued}:                2,
		{model.NoticeDrain, model.NoticeNotQueued}:             2,
		{model.NoticeCompletion, model.NoticeReceiverReported}: 1,
		{model.NoticeCompletion, model.NoticeQueued}:           1,
	}
	if len(counts) != len(want) {
		t.Fatalf("counts %v want %v", counts, want)
	}
	for k, v := range want {
		if counts[k] != v {
			t.Fatalf("counts %v want %v", counts, want)
		}
	}
	all, _ = s.Notices(ctx, t0.Add(-time.Hour), 100)
	for _, n := range all {
		if n.MsgID == "m2" && (n.State != model.NoticeReceiverReported || n.PeerStatus != "held" || n.PeerStatusAt == nil) {
			t.Fatalf("m2 %+v", n)
		}
	}
}
