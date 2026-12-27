package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
)

// JobGate returns the gate block of a job's settled exit receipt: nil
// with no error while no receipt was recorded or the job was not a gate.
func (s *Store) JobGate(ctx context.Context, placementID string) (*accounting.Gate, error) {
	var core string
	err := s.db.QueryRowContext(ctx, `SELECT core_json FROM fleet_job_exits WHERE placement_id=?`, placementID).Scan(&core)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r accounting.ExitReceipt
	if err := json.Unmarshal([]byte(core), &r); err != nil {
		return nil, err
	}
	return r.Gate, nil
}
