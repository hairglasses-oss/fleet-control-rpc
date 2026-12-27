// Package delivery keeps the controller's notice delivery ledger: every
// drain and completion notice the controller posts is recorded with the
// relay's own verdict and wire msg_id, and a poller asks that relay for the
// receiving session's peer_message_status frame (GET /v1/status/{msg_id}).
//
// The ladder is the weakest proven state: a send proves at most QUEUED; only a
// frame the receiving session itself sent raises a row above it, and its text
// is kept verbatim. Nothing here ever writes "delivered" or "read" from a send,
// retries a send, or changes a placement, lease or host.
package delivery

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Poll bounds.
const (
	// PollWindow: rows older than this are no longer polled (a receiver frame
	// arrives within seconds when it arrives at all; the relay keeps statuses
	// in memory only, so a relay restart loses them).
	PollWindow = time.Hour
	// PollEvery: the minimum gap between two polls of one row.
	PollEvery = time.Minute
	// PollBatch caps the rows polled per tick.
	PollBatch = 50
)

// Ledger records notices and polls their status.
type Ledger struct {
	Store model.NoticeStore
	// Get fetches url and returns the HTTP status and body; the caller owns the
	// timeout.
	Get  func(ctx context.Context, url string) (status int, body []byte, err error)
	Now  func() time.Time
	Logf func(string, ...any)
}

func (l *Ledger) now() time.Time {
	if l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

func (l *Ledger) logf(f string, a ...any) {
	if l.Logf != nil {
		l.Logf(f, a...)
	}
}

// Record appends one notice outcome. A failure is logged, never returned: the
// ledger observes sends, it does not gate them.
func (l *Ledger) Record(ctx context.Context, kind, ref, msgID, relayBase, verdict string, at time.Time) {
	if l == nil || l.Store == nil {
		return
	}
	if msgID == "" {
		relayBase = "" // nothing to poll without the wire id
	}
	n := model.Notice{MsgID: msgID, Kind: kind, Ref: ref, Relay: relayBase, SentAt: at.UTC(), Verdict: verdict}
	if err := l.Store.RecordNotice(ctx, n); err != nil {
		l.logf("delivery: record %s %s: %v", kind, ref, err)
	}
}

// statusFrame is the relay's StatusEvent (internal/mesh/relay): the last
// peer_message_status frame the receiving session sent for a msg_id.
type statusFrame struct {
	Status string    `json:"status"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// TickResult counts one poll pass.
type TickResult struct {
	Polled, Reported, NoFrame, Failed int
}

// Tick polls up to PollBatch queued rows from the last PollWindow. A 404 (the
// relay has no frame) or any failure leaves the row queued; a 200 with a
// non-empty status records it. It never re-sends anything.
func (l *Ledger) Tick(ctx context.Context) (TickResult, error) {
	var res TickResult
	if l == nil || l.Store == nil || l.Get == nil {
		return res, nil
	}
	now := l.now()
	rows, err := l.Store.PendingNotices(ctx, now.Add(-PollWindow), now.Add(-PollEvery), PollBatch)
	if err != nil {
		return res, err
	}
	for _, n := range rows {
		if ctx.Err() != nil {
			break
		}
		if !strings.HasPrefix(n.Relay, "http://") {
			continue // never fetch a URL the controller did not build
		}
		res.Polled++
		status, body, err := l.Get(ctx, n.Relay+"/v1/status/"+url.PathEscape(n.MsgID))
		var f statusFrame
		switch {
		case err != nil:
			res.Failed++
			l.logf("delivery: status %s via %s: %v", n.MsgID, n.Relay, err)
		case status == 200 && json.Unmarshal(body, &f) == nil && strings.TrimSpace(f.Status) != "":
			at := f.At
			if at.IsZero() || at.After(now) {
				at = now
			}
			if err := l.Store.MarkNoticeChecked(ctx, n.MsgID, strings.TrimSpace(f.Status), f.Reason, at.UTC(), now); err != nil {
				return res, err
			}
			res.Reported++
			continue
		case status == 404:
			res.NoFrame++
		default:
			res.Failed++
			l.logf("delivery: status %s via %s: HTTP %d", n.MsgID, n.Relay, status)
		}
		if err := l.Store.MarkNoticeChecked(ctx, n.MsgID, "", "", time.Time{}, now); err != nil {
			return res, err
		}
	}
	return res, nil
}
