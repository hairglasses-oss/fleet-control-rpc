package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/ledger"
)

// AccountingMetrics takes a consistent store snapshot. Aggregate counts cover
// the entire ledger; only the current/recent session detail is capped.
func (s *Store) AccountingMetrics(ctx context.Context, now time.Time) (accounting.Metrics, error) {
	out := accounting.Metrics{Placements: map[string]int64{}}
	err := s.withTx(ctx, func(q queryer) error {
		rows, err := q.QueryContext(ctx, `SELECT
 (SELECT value FROM fleet_host_labels WHERE hid=h.hid AND axis='cpu'),
 (SELECT value FROM fleet_host_labels WHERE hid=h.hid AND axis='mem'),
 (SELECT value FROM fleet_host_labels WHERE hid=h.hid AND axis='gpu'),
 (SELECT value FROM fleet_host_labels WHERE hid=h.hid AND axis='host'),
 (SELECT value FROM fleet_host_labels WHERE hid=h.hid AND axis='net'),
 (SELECT COUNT(*) FROM fleet_host_leases WHERE hid=h.hid),h.seats_total,h.iperf3_mbps,h.iperf3_at FROM fleet_hosts h`)
		if err != nil {
			return err
		}
		err = collect(rows, func() error {
			var c, m, g, h, n sql.NullString
			var used, total int
			var mbps sql.NullFloat64
			var mbpsAt sql.NullString
			if err := rows.Scan(&c, &m, &g, &h, &n, &used, &total, &mbps, &mbpsAt); err != nil {
				return err
			}
			seat := accounting.SeatMetric{CPU: c.String, Mem: m.String, GPU: g.String, Host: h.String, Net: n.String, Used: used, Total: total}
			at, err := parseNullTS(mbpsAt)
			if err != nil {
				return err
			}
			// Only a sample under Iperf3FreshWindow old is exported.
			if mbps.Valid && at != nil && now.Sub(*at) < accounting.Iperf3FreshWindow {
				v := mbps.Float64
				seat.Iperf3Mbps = &v
			}
			out.Seats = append(out.Seats, seat)
			return nil
		})
		if err != nil {
			return err
		}
		if err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM fleet_lease_history WHERE release_reason='expired'`).Scan(&out.LeaseExpiries); err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT p.placement_id,p.state,COALESCE(l.started_at,p.started_at),COALESCE(l.ended_at,p.ended_at),
 l.cost_usd,l.host_rate_usd_h,l.budget_usd,b.usd,b.observed_at,
 (SELECT value FROM fleet_host_labels WHERE hid=p.hid AND axis='cpu'),
 (SELECT value FROM fleet_host_labels WHERE hid=p.hid AND axis='mem'),
 (SELECT value FROM fleet_host_labels WHERE hid=p.hid AND axis='gpu'),
 (SELECT value FROM fleet_host_labels WHERE hid=p.hid AND axis='host'),
 json_extract(p.request_json,'$.budget_usd')
 FROM fleet_placements p LEFT JOIN fleet_ledger l USING(placement_id) LEFT JOIN fleet_provider_spend b USING(placement_id)
 ORDER BY CASE WHEN p.state IN ('RUNNING','START_UNKNOWN','LAUNCHING') THEN 0 ELSE 1 END,p.created_at DESC,p.placement_id`)
		if err != nil {
			return err
		}
		return collect(rows, func() error {
			var id, state string
			var start, end, observed, c, m, g, h sql.NullString
			var cost, rate, budget, spend, requestBudget sql.NullFloat64
			if err := rows.Scan(&id, &state, &start, &end, &cost, &rate, &budget, &spend, &observed, &c, &m, &g, &h, &requestBudget); err != nil {
				return err
			}
			out.Placements[state]++
			started, err := parseNullTS(start)
			if err != nil {
				return err
			}
			ended, err := parseNullTS(end)
			if err != nil {
				return err
			}
			total := ptrF(cost)
			if !isTerminal(state) {
				ended = &now
				pricing := ptrF(rate)
				if pricing == nil {
					pricing = ledger.Rate(ptrStr(c), ptrStr(m), ptrStr(g), ptrStr(h))
				}
				// Live provider observations older than the accounting cadence are unknown.
				dollars := ptrF(spend)
				at, err := parseNullTS(observed)
				if err != nil {
					return err
				}
				if at == nil || now.Sub(*at) > 15*time.Minute {
					dollars = nil
				}
				total = accounting.Total(pricing, dollars, started, ended)
			}
			cap := budget.Float64
			if !budget.Valid {
				cap = requestBudget.Float64
			}
			if cap <= 0 {
				cap = 10
			}
			breach := total != nil && *total > 2*cap
			if total == nil {
				out.UnknownCosts++
			}
			if breach {
				out.BudgetBreaches++
			}
			sample := accounting.SessionMetric{PlacementID: id, BudgetBreach: breach}
			if total != nil && started != nil && ended != nil && ended.After(*started) {
				rate := *total / ended.Sub(*started).Hours()
				sample.USDHour = &rate
			}
			if len(out.Sessions) < accounting.SessionSlots {
				out.Sessions = append(out.Sessions, sample)
			} else {
				out.SessionsOmitted++
			}
			return nil
		})
	})
	return out, err
}
