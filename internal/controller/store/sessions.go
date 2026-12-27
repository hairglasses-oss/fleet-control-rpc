package store

import (
	"context"
	"fmt"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func normInbox(s string) string {
	switch s {
	case "uds", "tmux", "none":
		return s
	}
	return "none"
}

// ReplaceSessions replaces every session row of hid in one transaction and
// stamps the per-host meta row (observed_at from the body, received_at=now).
func (s *Store) ReplaceSessions(ctx context.Context, hid string, body model.SessionsBody, now time.Time) error {
	if hid == "" {
		return fmt.Errorf("store: ReplaceSessions: empty hid")
	}
	return s.withTx(ctx, func(q queryer) error {
		if _, err := q.ExecContext(ctx, `DELETE FROM fleet_sessions WHERE hid=?`, hid); err != nil {
			return err
		}
		for _, se := range body.Sessions {
			if _, err := q.ExecContext(ctx, `INSERT OR REPLACE INTO fleet_sessions (hid, session_id, name, name_source, tool,
 kind, status, cwd, pid, proc_start, tmux, job_id, inbox, seen_at, observed_at)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				hid, se.SessionID, se.Name, se.NameSource, se.Tool, se.Kind, se.Status, se.Cwd, se.Pid,
				se.ProcStart, se.Tmux, se.JobID, normInbox(se.Inbox), ts(se.SeenAt), ts(body.ObservedAt)); err != nil {
				return err
			}
		}
		_, err := q.ExecContext(ctx, `INSERT INTO fleet_sessions_meta (hid, observed_at, received_at) VALUES (?,?,?)
ON CONFLICT(hid) DO UPDATE SET observed_at=excluded.observed_at, received_at=excluded.received_at`,
			hid, ts(body.ObservedAt), ts(now))
		return err
	})
}

// Sessions returns the host's rows ordered by session_id and whether they are
// stale (no meta row, or received more than SessionsStaleOver before now).
// Rows are never deleted by staleness.
func (s *Store) Sessions(ctx context.Context, hid string, now time.Time) ([]model.Session, bool, error) {
	out := []model.Session{}
	stale := true
	err := s.withTx(ctx, func(q queryer) error {
		var recv string
		err := q.QueryRowContext(ctx, `SELECT received_at FROM fleet_sessions_meta WHERE hid=?`, hid).Scan(&recv)
		switch {
		case err == nil:
			t, err := parseTS(recv)
			if err != nil {
				return err
			}
			stale = now.Sub(t) > model.SessionsStaleOver
		case isNoRows(err):
			stale = true
		default:
			return err
		}
		rows, err := q.QueryContext(ctx, `SELECT session_id, name, name_source, tool, kind, status, cwd, pid, proc_start,
 tmux, job_id, inbox, seen_at FROM fleet_sessions WHERE hid=? ORDER BY session_id`, hid)
		if err != nil {
			return err
		}
		return collect(rows, func() error {
			var se model.Session
			var seen string
			if err := rows.Scan(&se.SessionID, &se.Name, &se.NameSource, &se.Tool, &se.Kind, &se.Status, &se.Cwd,
				&se.Pid, &se.ProcStart, &se.Tmux, &se.JobID, &se.Inbox, &seen); err != nil {
				return err
			}
			t, err := parseTS(seen)
			if err != nil {
				return err
			}
			se.SeenAt = t
			out = append(out, se)
			return nil
		})
	})
	if err != nil {
		return nil, false, err
	}
	return out, stale, nil
}
