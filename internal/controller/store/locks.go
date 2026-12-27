package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// RepoLockHolder returns the id of the placement that holds lock:repo:<repo>,
// or "" when the lock is free. A lock is held by a placement that is not in a
// terminal state, has a chosen host (a refused placement never holds a lock),
// and whose lease, once acquired, has neither been released nor missed its
// heartbeat ttl. A placement that has not acquired a lease yet is in flight
// and holds the lock. The lock therefore frees when the placement ends
// (Release moves it to a terminal state) or its lease expires.
func (s *Store) RepoLockHolder(ctx context.Context, repo string, now time.Time) (string, error) {
	if repo == "" {
		return "", nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT placement_id FROM fleet_placements
WHERE json_extract(request_json,'$.lock_repo') = ?
  AND state IN ('QUEUED','RESERVED','LAUNCHING','RUNNING','START_UNKNOWN')
  AND COALESCE(json_extract(decision_json,'$.chosen'),'') <> ''
ORDER BY created_at, placement_id`, repo)
	if err != nil {
		return "", err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return "", err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", err
	}
	_ = rows.Close()
	for _, id := range ids {
		ls, err := queryLeases(ctx, s.db, "WHERE placement_id=?", id)
		if err != nil {
			return "", err
		}
		if len(ls) == 0 {
			// No live lease: either in flight, or the lease row moved to
			// history when it was released or expired.
			var reason sql.NullString
			err := s.db.QueryRowContext(ctx, `SELECT release_reason FROM fleet_lease_history
WHERE placement_id=? ORDER BY id DESC LIMIT 1`, id).Scan(&reason)
			if errors.Is(err, sql.ErrNoRows) {
				return id, nil
			}
			if err != nil {
				return "", err
			}
			continue // lease ended (released or expired): lock is free
		}
		if !ls[0].Expired(now) {
			return id, nil
		}
	}
	return "", nil
}
