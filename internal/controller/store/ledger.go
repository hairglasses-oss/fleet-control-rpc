package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func nullF(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}

func nullI64(i *int64) any {
	if i == nil {
		return nil
	}
	return *i
}

func ptrStr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func ptrF(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	v := nf.Float64
	return &v
}

func ptrI64(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

const ledgerCols = `placement_id, kind, hid, unit, account_slot, started_at, ended_at, exit_code, cpu_s, peak_rss_bytes,
 io_bytes, host_rate_usd_h, model_spend_usd, cost_usd, cpu_class, mem_class, gpu_class, host_class, net_class,
 requester, budget_usd, preempted, preempted_by, st_classes, artifact_url, model_spend_source, provider_session_id`

// InsertLedger upserts one ledger row by placement_id.
func (s *Store) InsertLedger(ctx context.Context, row model.LedgerRow) error {
	if row.PlacementID == "" {
		return fmt.Errorf("store: InsertLedger: empty placement id")
	}
	classes := row.StClasses
	if classes == nil {
		classes = []string{}
	}
	cj, err := json.Marshal(classes)
	if err != nil {
		return err
	}
	preempted := 0
	if row.Preempted {
		preempted = 1
	}
	return s.withTx(ctx, func(q queryer) error { return insertLedger(ctx, q, row, string(cj), preempted) })
}

func insertLedger(ctx context.Context, q queryer, row model.LedgerRow, cj string, preempted int) error {
	_, err := q.ExecContext(ctx, `INSERT INTO fleet_ledger (`+ledgerCols+`)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(placement_id) DO UPDATE SET
 cpu_s=COALESCE(fleet_ledger.cpu_s,excluded.cpu_s),
 peak_rss_bytes=COALESCE(fleet_ledger.peak_rss_bytes,excluded.peak_rss_bytes),
 io_bytes=COALESCE(fleet_ledger.io_bytes,excluded.io_bytes)`,
		row.PlacementID, row.Kind, row.Hid, row.Unit, nullStr(row.AccountSlot), nullTS(row.StartedAt),
		nullTS(row.EndedAt), nullInt(row.ExitCode), nullF(row.CPUSeconds), nullI64(row.PeakRSSBytes),
		nullI64(row.IOBytes), nullF(row.HostRateUSDH), nullF(row.ModelSpendUSD), nullF(row.CostUSD),
		nullStr(row.CPUClass), nullStr(row.MemClass), nullStr(row.GPUClass), nullStr(row.HostClass),
		nullStr(row.NetClass), nullStr(row.Requester), nullF(row.BudgetUSD), preempted,
		nullStr(row.PreemptedBy), cj, nullStr(row.ArtifactURL), nullStr(row.ModelSpendSource), nullStr(row.ProviderSessionID))
	if err != nil {
		return err
	}
	return refreshSpend(ctx, q, row.PlacementID)
}

// Ledger returns up to limit rows (<= 0 means 200), newest ended_at first,
// rows without ended_at last.
func (s *Store) Ledger(ctx context.Context, limit int) ([]model.LedgerRow, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+ledgerCols+` FROM fleet_ledger
ORDER BY ended_at IS NULL, ended_at DESC, placement_id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	out := []model.LedgerRow{}
	err = collect(rows, func() error {
		var r model.LedgerRow
		var slot, started, ended, cpuC, memC, gpuC, hostC, netC, req, preBy, artifact, source, session sql.NullString
		var exit, rss, io sql.NullInt64
		var cpu, rate, spend, cost, budget sql.NullFloat64
		var preempted int
		var classes string
		if err := rows.Scan(&r.PlacementID, &r.Kind, &r.Hid, &r.Unit, &slot, &started, &ended, &exit, &cpu, &rss,
			&io, &rate, &spend, &cost, &cpuC, &memC, &gpuC, &hostC, &netC, &req, &budget, &preempted, &preBy, &classes, &artifact, &source, &session); err != nil {
			return err
		}
		r.AccountSlot = ptrStr(slot)
		r.ArtifactURL = ptrStr(artifact)
		r.ModelSpendSource = ptrStr(source)
		r.ProviderSessionID = ptrStr(session)
		var err error
		if r.StartedAt, err = parseNullTS(started); err != nil {
			return err
		}
		if r.EndedAt, err = parseNullTS(ended); err != nil {
			return err
		}
		if exit.Valid {
			v := int(exit.Int64)
			r.ExitCode = &v
		}
		r.CPUSeconds = ptrF(cpu)
		r.PeakRSSBytes = ptrI64(rss)
		r.IOBytes = ptrI64(io)
		r.HostRateUSDH = ptrF(rate)
		r.ModelSpendUSD = ptrF(spend)
		r.CostUSD = ptrF(cost)
		r.CPUClass = ptrStr(cpuC)
		r.MemClass = ptrStr(memC)
		r.GPUClass = ptrStr(gpuC)
		r.HostClass = ptrStr(hostC)
		r.NetClass = ptrStr(netC)
		r.Requester = ptrStr(req)
		r.BudgetUSD = ptrF(budget)
		r.Preempted = preempted != 0
		r.PreemptedBy = ptrStr(preBy)
		if err := json.Unmarshal([]byte(classes), &r.StClasses); err != nil {
			return fmt.Errorf("store: ledger %q st_classes: %w", r.PlacementID, err)
		}
		out = append(out, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
