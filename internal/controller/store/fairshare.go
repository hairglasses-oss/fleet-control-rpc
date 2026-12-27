package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// HolderRuns returns the seat occupancy of every placement that started and
// was still running at or after since: running placements with no end,
// and terminal ones whose ended_at is at or after since. A terminal placement
// with no ended_at recorded is skipped (its occupancy is unknown, never
// guessed).
func (s *Store) HolderRuns(ctx context.Context, since time.Time) ([]model.HolderRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(json_extract(request_json,'$.holder'),''), state, started_at, ended_at
FROM fleet_placements
WHERE started_at IS NOT NULL
  AND (state IN ('RESERVED','LAUNCHING','RUNNING','START_UNKNOWN') OR ended_at >= ?)`, ts(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.HolderRun
	for rows.Next() {
		var holder, state, started string
		var ended sql.NullString
		if err := rows.Scan(&holder, &state, &started, &ended); err != nil {
			return nil, err
		}
		st, err := time.Parse(tsLayout, started)
		if err != nil {
			return nil, err
		}
		r := model.HolderRun{Holder: holder, Start: st}
		if ended.Valid {
			e, err := time.Parse(tsLayout, ended.String)
			if err != nil {
				return nil, err
			}
			r.End = &e
		} else if state == model.PlExited || state == model.PlFailed || state == model.PlPreempted || state == model.PlCancelled {
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
