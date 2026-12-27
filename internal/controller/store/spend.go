package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func migrateAccounting(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(fleet_ledger)`)
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	err = collect(rows, func() error {
		var id, nn, pk int
		var name, typ string
		var def any
		if err := rows.Scan(&id, &name, &typ, &nn, &def, &pk); err != nil {
			return err
		}
		cols[name] = true
		return nil
	})
	if err != nil {
		return err
	}
	for _, name := range []string{"artifact_url", "model_spend_source", "provider_session_id"} {
		if !cols[name] {
			if _, err = db.ExecContext(ctx, `ALTER TABLE fleet_ledger ADD COLUMN `+name+` TEXT`); err != nil {
				return err
			}
		}
	}
	// Earlier rows mislabeled host-only cost as a complete dollar total.
	if _, err = db.ExecContext(ctx, `UPDATE fleet_ledger SET cost_usd=NULL WHERE model_spend_usd IS NULL`); err != nil {
		return err
	}
	// The independent valuation stored beside each reading. Rows written
	// before the check existed keep NULL basis and count as unchecked.
	rows, err = db.QueryContext(ctx, `PRAGMA table_info(fleet_provider_spend)`)
	if err != nil {
		return err
	}
	spendCols := map[string]bool{}
	err = collect(rows, func() error {
		var id, nn, pk int
		var name, typ string
		var def any
		if err := rows.Scan(&id, &name, &typ, &nn, &def, &pk); err != nil {
			return err
		}
		spendCols[name] = true
		return nil
	})
	if err != nil {
		return err
	}
	for _, c := range []struct{ name, typ string }{{"check_usd", "REAL"}, {"check_basis", "TEXT"}, {"price_version", "TEXT"}} {
		if !spendCols[c.name] {
			if _, err = db.ExecContext(ctx, `ALTER TABLE fleet_provider_spend ADD COLUMN `+c.name+` `+c.typ); err != nil {
				return err
			}
		}
	}
	return nil
}

// SpendChecks returns every FINAL provider reading observed at or after since,
// with its stored independent valuation, oldest first.
func (s *Store) SpendChecks(ctx context.Context, since time.Time) ([]model.SpendCheckRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT placement_id,provider,account_slot,observed_at,usd,source,check_usd,check_basis,price_version
 FROM fleet_provider_spend WHERE final=1 AND observed_at IS NOT NULL AND observed_at>=? ORDER BY observed_at,placement_id`, ts(since))
	if err != nil {
		return nil, err
	}
	var out []model.SpendCheckRow
	err = collect(rows, func() error {
		var r model.SpendCheckRow
		var observed string
		var usd, check sql.NullFloat64
		var source, basis, version sql.NullString
		if err := rows.Scan(&r.PlacementID, &r.Provider, &r.AccountSlot, &observed, &usd, &source, &check, &basis, &version); err != nil {
			return err
		}
		at, err := parseTS(observed)
		if err != nil {
			return err
		}
		r.ObservedAt, r.ReportedUSD, r.Source = at, ptrF(usd), ptrStr(source)
		r.CheckUSD, r.CheckBasis, r.PriceVersion = ptrF(check), ptrStr(basis), ptrStr(version)
		out = append(out, r)
		return nil
	})
	return out, err
}

func (s *Store) RecordProviderSpend(ctx context.Context, hid string, r accounting.Report, now time.Time) error {
	reading, err := accounting.Project(r.Binding, r.Native)
	if err != nil {
		return err
	}
	if r.ObservedAt.IsZero() || r.ObservedAt.After(now.Add(time.Minute)) {
		return model.ErrConflict
	}
	return s.withTx(ctx, func(q queryer) error {
		var host, provider, slot, session, created string
		var observed sql.NullString
		var usd sql.NullFloat64
		var final int
		err := q.QueryRowContext(ctx, `SELECT COALESCE(p.hid,''),b.provider,b.account_slot,b.session_id,p.created_at,b.observed_at,b.usd,b.final
 FROM fleet_provider_spend b JOIN fleet_placements p USING(placement_id) WHERE b.placement_id=?`, r.PlacementID).Scan(&host, &provider, &slot, &session, &created, &observed, &usd, &final)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		if host != hid || provider != r.Provider || slot != r.AccountSlot || session != r.SessionID {
			return model.ErrConflict
		}
		start, err := parseTS(created)
		if err != nil {
			return err
		}
		if r.ObservedAt.Before(start) {
			return model.ErrConflict
		}
		if observed.Valid {
			prev, err := parseTS(observed.String)
			if err != nil {
				return err
			}
			if r.ObservedAt.Before(prev) {
				return nil
			} // Out-of-order cumulative report.
			if r.ObservedAt.Equal(prev) {
				if reading.USD != nil && usd.Valid && *reading.USD != usd.Float64 {
					return model.ErrConflict
				}
				if (usd.Valid && (final != 0 || !r.Final)) || reading.USD == nil {
					return nil
				}
			}
		}
		// An unavailable reading cannot replace or freshen a known reading.
		if reading.USD == nil {
			return nil
		}
		if final != 0 && !r.Final {
			return model.ErrConflict
		}
		if usd.Valid && *reading.USD < usd.Float64 {
			return model.ErrConflict
		}
		check := accounting.CheckReport(r.Provider, r.Native)
		_, err = q.ExecContext(ctx, `UPDATE fleet_provider_spend SET observed_at=?,usd=?,source=?,final=?,check_usd=?,check_basis=?,price_version=? WHERE placement_id=?`,
			ts(r.ObservedAt), *reading.USD, reading.Source, r.Final, nullF(check.USD), check.Basis, check.Version, r.PlacementID)
		if err != nil {
			return err
		}
		return refreshSpend(ctx, q, r.PlacementID)
	})
}

func refreshSpend(ctx context.Context, q queryer, id string) error {
	var rate, spend sql.NullFloat64
	var final sql.NullInt64
	var start, end, slot, source, session sql.NullString
	err := q.QueryRowContext(ctx, `SELECT l.host_rate_usd_h,l.started_at,l.ended_at,b.usd,b.account_slot,b.source,b.session_id,b.final
 FROM fleet_ledger l LEFT JOIN fleet_provider_spend b USING(placement_id) WHERE l.placement_id=?`, id).Scan(&rate, &start, &end, &spend, &slot, &source, &session, &final)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Rows manually imported with no binding retain their existing explicit spend.
	if !slot.Valid {
		return nil
	}
	started, err := parseNullTS(start)
	if err != nil {
		return err
	}
	ended, err := parseNullTS(end)
	if err != nil {
		return err
	}
	total := accounting.Total(ptrF(rate), ptrF(spend), started, ended)
	if final.Int64 != 1 {
		total = nil
	}
	_, err = q.ExecContext(ctx, `UPDATE fleet_ledger SET account_slot=?,model_spend_usd=?,cost_usd=?,model_spend_source=?,provider_session_id=? WHERE placement_id=?`, nullStr(ptrStr(slot)), nullF(ptrF(spend)), nullF(total), nullStr(ptrStr(source)), nullStr(ptrStr(session)), id)
	return err
}
