package model

import (
	"context"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
)

// Notice delivery ledger. The controller sends two kinds of plain-text
// notices through a host's relay: drain (host entering draining/mobile) and
// completion (a job's holder). A send proves at most that the relay QUEUED the
// message; anything above that comes only from the receiving session's own
// peer_message_status frame, which the relay keeps by wire msg_id and serves
// at GET /v1/status/{msg_id}. Nothing here ever reads "delivered" or "read"
// out of a send.

// Notice kinds and derived states (fixed vocabularies; metric labels).
const (
	NoticeDrain      = "drain"
	NoticeCompletion = "completion"

	// NoticeQueued: the relay answered QUEUED; no receiver frame yet.
	NoticeQueued = "queued"
	// NoticeReceiverReported: the receiving session sent a peer_message_status
	// frame (its status text is kept verbatim in PeerStatus).
	NoticeReceiverReported = "receiver_reported"
	// NoticeNotQueued: the relay answered something other than QUEUED, or the
	// post never completed.
	NoticeNotQueued = "not_queued"
)

// The label vocabularies live in accounting (which model imports); the
// constants above must match them (TestNoticeVocabulary).
var (
	NoticeKinds  = accounting.NoticeKinds
	NoticeStates = accounting.NoticeStates
)

// Notice is one ledger row.
type Notice struct {
	MsgID        string     `json:"msg_id"` // relay wire msg_id; empty for a notice that was never queued
	Kind         string     `json:"kind"`
	Ref          string     `json:"ref"` // drain: hid[/session]; completion: placement id
	Relay        string     `json:"relay,omitempty"`
	SentAt       time.Time  `json:"sent_at"`
	Verdict      string     `json:"verdict"` // the relay's own verdict, verbatim
	PeerStatus   string     `json:"peer_status,omitempty"`
	PeerReason   string     `json:"peer_reason,omitempty"`
	PeerStatusAt *time.Time `json:"peer_status_at,omitempty"`
	CheckedAt    *time.Time `json:"checked_at,omitempty"`
	Checks       int        `json:"checks"`
	State        string     `json:"state"`
}

// NoticeState derives the state from what the row proves.
func NoticeState(n Notice) string {
	switch {
	case n.PeerStatus != "":
		return NoticeReceiverReported
	case n.Verdict == "QUEUED":
		// Queued even without a wire msg_id (an older relay); it just cannot
		// be polled for a receiver frame.
		return NoticeQueued
	}
	return NoticeNotQueued
}

// NoticeStore is the optional store side of the ledger.
type NoticeStore interface {
	RecordNotice(ctx context.Context, n Notice) error
	// PendingNotices: queued rows with no receiver frame, sent after since and
	// last checked before checkedBefore (or never), oldest check first.
	PendingNotices(ctx context.Context, since, checkedBefore time.Time, limit int) ([]Notice, error)
	// MarkNoticeChecked records one status poll; peerStatus empty means the
	// relay had no frame (the row stays queued).
	MarkNoticeChecked(ctx context.Context, msgID, peerStatus, peerReason string, peerAt, now time.Time) error
	Notices(ctx context.Context, since time.Time, limit int) ([]Notice, error)
	// NoticeCounts counts rows sent after since by [kind, state].
	NoticeCounts(ctx context.Context, since time.Time) (map[[2]string]int64, error)
}
