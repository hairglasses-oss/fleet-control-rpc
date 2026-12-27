package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var _ model.NoticeStore = (*Store)(nil)

// NoticeKeep is how long ledger rows are kept.
const NoticeKeep = 30 * 24 * time.Hour

// migrateNotices creates the notice delivery ledger. A
// notice the relay never queued has no wire msg_id, so the key is a local
// sequence and msg_id is unique only when present.
func migrateNotices(ctx context.Context, db *sql.DB) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS fleet_notice_delivery (
  seq            INTEGER PRIMARY KEY AUTOINCREMENT,
  msg_id         TEXT NOT NULL DEFAULT '',
  kind           TEXT NOT NULL,
  ref            TEXT NOT NULL,
  relay          TEXT NOT NULL DEFAULT '',
  sent_at        TEXT NOT NULL,
  verdict        TEXT NOT NULL,
  peer_status    TEXT NOT NULL DEFAULT '',
  peer_reason    TEXT NOT NULL DEFAULT '',
  peer_status_at TEXT,
  checked_at     TEXT,
  checks         INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS fleet_notice_delivery_msg ON fleet_notice_delivery(msg_id) WHERE msg_id<>''`,
		`CREATE INDEX IF NOT EXISTS fleet_notice_delivery_sent ON fleet_notice_delivery(sent_at)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// clip bounds a stored text field.
func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// RecordNotice appends one notice; a repeated msg_id is ignored (the first
// record wins) and rows older than NoticeKeep are dropped.
func (s *Store) RecordNotice(ctx context.Context, n model.Notice) error {
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO fleet_notice_delivery (msg_id, kind, ref, relay, sent_at, verdict)
VALUES (?,?,?,?,?,?)`, clip(n.MsgID, 128), n.Kind, clip(n.Ref, 256), clip(n.Relay, 256), ts(n.SentAt), clip(n.Verdict, 64)); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM fleet_notice_delivery WHERE sent_at<?`, ts(n.SentAt.Add(-NoticeKeep)))
	return err
}

const noticeCols = `msg_id, kind, ref, relay, sent_at, verdict, peer_status, peer_reason, peer_status_at, checked_at, checks`

func scanNotices(rows *sql.Rows) ([]model.Notice, error) {
	defer rows.Close()
	var out []model.Notice
	for rows.Next() {
		var n model.Notice
		var sent string
		var peerAt, checked sql.NullString
		if err := rows.Scan(&n.MsgID, &n.Kind, &n.Ref, &n.Relay, &sent, &n.Verdict, &n.PeerStatus, &n.PeerReason, &peerAt, &checked, &n.Checks); err != nil {
			return nil, err
		}
		var err error
		if n.SentAt, err = parseTS(sent); err != nil {
			return nil, err
		}
		if n.PeerStatusAt, err = parseNullTS(peerAt); err != nil {
			return nil, err
		}
		if n.CheckedAt, err = parseNullTS(checked); err != nil {
			return nil, err
		}
		n.State = model.NoticeState(n)
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) PendingNotices(ctx context.Context, since, checkedBefore time.Time, limit int) ([]model.Notice, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+noticeCols+` FROM fleet_notice_delivery
WHERE verdict='QUEUED' AND msg_id<>'' AND relay<>'' AND peer_status='' AND sent_at>=? AND (checked_at IS NULL OR checked_at<?)
ORDER BY COALESCE(checked_at, '') ASC, seq ASC LIMIT ?`, ts(since), ts(checkedBefore), limit)
	if err != nil {
		return nil, err
	}
	return scanNotices(rows)
}

func (s *Store) MarkNoticeChecked(ctx context.Context, msgID, peerStatus, peerReason string, peerAt, now time.Time) error {
	if peerStatus == "" {
		_, err := s.db.ExecContext(ctx, `UPDATE fleet_notice_delivery SET checked_at=?, checks=checks+1 WHERE msg_id=? AND msg_id<>''`, ts(now), msgID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE fleet_notice_delivery SET checked_at=?, checks=checks+1, peer_status=?, peer_reason=?, peer_status_at=?
WHERE msg_id=? AND msg_id<>''`, ts(now), clip(peerStatus, 64), clip(peerReason, 512), ts(peerAt), msgID)
	return err
}

func (s *Store) Notices(ctx context.Context, since time.Time, limit int) ([]model.Notice, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+noticeCols+` FROM fleet_notice_delivery WHERE sent_at>=? ORDER BY seq DESC LIMIT ?`, ts(since), limit)
	if err != nil {
		return nil, err
	}
	return scanNotices(rows)
}

func (s *Store) NoticeCounts(ctx context.Context, since time.Time) (map[[2]string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind,
 CASE WHEN peer_status<>'' THEN ? WHEN verdict='QUEUED' THEN ? ELSE ? END, COUNT(*)
 FROM fleet_notice_delivery WHERE sent_at>=? GROUP BY 1, 2`,
		model.NoticeReceiverReported, model.NoticeQueued, model.NoticeNotQueued, ts(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]int64{}
	for rows.Next() {
		var kind, state string
		var n int64
		if err := rows.Scan(&kind, &state, &n); err != nil {
			return nil, err
		}
		out[[2]string{kind, state}] = n
	}
	return out, rows.Err()
}
