package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// ScopeClaims returns every placement that holds a write-scope claim at now
// , oldest first: a placement whose request carries a scope and that has
// a chosen host, while it is not terminal, plus a terminal one that started
// and ended within model.ScopeReleaseAfter of now. A lease expiry does not
// free a claim: expiry does not settle running work, which may still be
// writing.
func (s *Store) ScopeClaims(ctx context.Context, now time.Time) ([]model.ScopeClaim, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT placement_id, state,
  COALESCE(json_extract(request_json,'$.holder'),''), json_extract(request_json,'$.scope')
FROM fleet_placements
WHERE json_type(request_json,'$.scope') = 'array'
  AND COALESCE(json_extract(decision_json,'$.chosen'),'') <> ''
  AND (state IN ('QUEUED','RESERVED','LAUNCHING','RUNNING','START_UNKNOWN')
    OR (state IN ('EXITED','FAILED','PREEMPTED','CANCELLED')
        AND started_at IS NOT NULL AND COALESCE(ended_at, started_at) >= ?))
ORDER BY created_at, placement_id`, ts(now.Add(-model.ScopeReleaseAfter)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ScopeClaim
	for rows.Next() {
		var c model.ScopeClaim
		var raw sql.NullString
		if err := rows.Scan(&c.PlacementID, &c.State, &c.Holder, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw.String), &c.Scope); err != nil {
			return nil, err
		}
		if len(c.Scope) > 0 {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}
