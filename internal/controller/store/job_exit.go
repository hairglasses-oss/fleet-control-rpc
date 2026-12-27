package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/ledger"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// RecordJobExit settles lease, placement, receipt and ledger in one transaction.
// A receipt can arrive after absence reconciliation or expiry and seat reuse.
// It never changes a replacement lease or revives a terminal placement.
func (s *Store) RecordJobExit(ctx context.Context, hid string, r accounting.ExitReceipt, snap *model.HostSnapshot, now time.Time) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.EndedAt.After(now.Add(time.Minute)) {
		return model.ErrConflict
	}
	return s.withTx(ctx, func(q queryer) error {
		p, err := scanPlacement(q.QueryRowContext(ctx, `SELECT `+placementCols+` FROM fleet_placements WHERE placement_id=?`, r.PlacementID))
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		if p.Hid != hid || p.Kind != "job" || scopeUnit(p.Unit) != r.Unit || r.StartedAt.Before(p.CreatedAt.Add(-time.Minute)) {
			return model.ErrConflict
		}
		if p.State == model.PlQueued || p.State == model.PlReserved {
			return model.ErrBadState
		}
		if (p.Request.ArtifactURL == nil) != (r.ArtifactURL == nil) || p.Request.ArtifactURL != nil && *p.Request.ArtifactURL != *r.ArtifactURL {
			return model.ErrConflict
		}
		// A gate job's receipt names the repo and head the request asked
		// for, and only a gate job's receipt carries a gate block.
		if (p.Request.GateHead == "") != (r.Gate == nil) || r.Gate != nil && (r.Gate.Head != p.Request.GateHead || r.Gate.Repo != p.Request.GateRepo) {
			return model.ErrConflict
		}
		core := r
		core.CPUSeconds = nil
		core.PeakRSSBytes = nil
		core.IOBytes = nil
		core.ScopeResult = "" // an observation at send time, like usage
		core.StartedAt = core.StartedAt.UTC()
		core.EndedAt = core.EndedAt.UTC()
		b, _ := json.Marshal(core)
		var old string
		err = q.QueryRowContext(ctx, `SELECT core_json FROM fleet_job_exits WHERE placement_id=?`, r.PlacementID).Scan(&old)
		if err == nil && old != string(b) {
			return model.ErrConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Only the first receipt decides end_reason; a replay (same core, maybe
		// a later scope_result) leaves it as recorded.
		first := errors.Is(err, sql.ErrNoRows)
		if _, err = q.ExecContext(ctx, `INSERT INTO fleet_job_exits VALUES(?,?) ON CONFLICT DO NOTHING`, r.PlacementID, string(b)); err != nil {
			return err
		}
		leases, err := queryLeases(ctx, q, `WHERE placement_id=?`, r.PlacementID)
		if err != nil {
			return err
		}
		for _, l := range leases {
			if _, err = releaseLease(ctx, q, l, "exited", r.EndedAt); err != nil {
				return err
			}
		}
		state := p.State
		if state != model.PlPreempted && state != model.PlCancelled {
			state = model.PlExited
		}
		if _, err = q.ExecContext(ctx, `UPDATE fleet_placements SET state=?,started_at=?,ended_at=?,exit_code=? WHERE placement_id=?`, state, ts(r.StartedAt), ts(r.EndedAt), r.ExitCode, r.PlacementID); err != nil {
			return err
		}
		if first {
			// A stop or preemption keeps the reason its Release wrote; any
			// other end ("unit_absent" from an absence settle, or none) is
			// replaced by what the receipt says.
			reason := receiptEndReason(state, r)
			q2 := `UPDATE fleet_placements SET end_reason=? WHERE placement_id=?`
			if state == model.PlCancelled || state == model.PlPreempted {
				q2 = `UPDATE fleet_placements SET end_reason=COALESCE(end_reason,?) WHERE placement_id=?`
			}
			if _, err = q.ExecContext(ctx, q2, reason, r.PlacementID); err != nil {
				return err
			}
		}
		p.State = state
		p.StartedAt = &r.StartedAt
		p.EndedAt = &r.EndedAt
		p.ExitCode = &r.ExitCode
		row := ledger.RowFor(p, snap, r.EndedAt)
		row.ArtifactURL = r.ArtifactURL
		row.CPUSeconds = r.CPUSeconds
		row.PeakRSSBytes = r.PeakRSSBytes
		row.IOBytes = r.IOBytes
		classes, _ := json.Marshal(row.StClasses)
		preempted := 0
		if row.Preempted {
			preempted = 1
		}
		if err = insertLedger(ctx, q, row, string(classes), preempted); err != nil {
			return err
		}
		// Receipt times supersede controller observation times; core replay is fenced.
		_, err = q.ExecContext(ctx, `UPDATE fleet_ledger SET started_at=?,ended_at=?,exit_code=?,artifact_url=?,
 cpu_s=COALESCE(cpu_s,?),peak_rss_bytes=COALESCE(peak_rss_bytes,?),io_bytes=COALESCE(io_bytes,?) WHERE placement_id=?`, ts(r.StartedAt), ts(r.EndedAt), r.ExitCode, nullStr(r.ArtifactURL), nullF(r.CPUSeconds), nullI64(r.PeakRSSBytes), nullI64(r.IOBytes), r.PlacementID)
		if err != nil {
			return err
		}
		return refreshSpend(ctx, q, r.PlacementID)
	})
}
