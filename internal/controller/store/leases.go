package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const leaseCols = `hid, slot_index, placement_id, epoch, holder, unit, acquired_at, heartbeat_at, ttl_s, released_at, release_reason`

// availableSeatPredicate is shared by final admission and advertised capacity.
// The candidate fleet_host_seats table must be aliased as s. An expired lease
// does not prove its workload stopped. The current placement slot wins over
// history from earlier, unlaunched reservations. For legacy NULL slots recover
// the current lease or latest historical association; no association fences
// the whole host rather than guessing that NULL means seat zero.
const availableSeatPredicate = `s.retired=0
  AND NOT EXISTS (SELECT 1 FROM fleet_host_leases l WHERE l.hid=s.hid AND l.slot_index=s.slot_index)
  AND NOT EXISTS (SELECT 1 FROM fleet_placements p
    WHERE p.hid=s.hid AND p.state IN ('LAUNCHING','RUNNING','START_UNKNOWN')
      AND (p.slot_index=s.slot_index OR (p.slot_index IS NULL AND (
        s.slot_index=COALESCE(
          (SELECT l.slot_index FROM fleet_host_leases l WHERE l.placement_id=p.placement_id AND l.hid=s.hid),
          (SELECT h.slot_index FROM fleet_lease_history h WHERE h.placement_id=p.placement_id AND h.hid=s.hid ORDER BY h.id DESC LIMIT 1))
        OR (NOT EXISTS (SELECT 1 FROM fleet_host_leases l WHERE l.placement_id=p.placement_id AND l.hid=s.hid)
          AND NOT EXISTS (SELECT 1 FROM fleet_lease_history h WHERE h.placement_id=p.placement_id AND h.hid=s.hid))))))`

func scanLease(r rowScanner) (model.Lease, error) {
	var l model.Lease
	var acq, hb string
	var ttl int64
	var rel, reason sql.NullString
	if err := r.Scan(&l.Hid, &l.SlotIndex, &l.PlacementID, &l.Epoch, &l.Holder, &l.Unit, &acq, &hb, &ttl, &rel, &reason); err != nil {
		return model.Lease{}, err
	}
	var err error
	if l.AcquiredAt, err = parseTS(acq); err != nil {
		return model.Lease{}, err
	}
	if l.HeartbeatAt, err = parseTS(hb); err != nil {
		return model.Lease{}, err
	}
	l.TTL = time.Duration(ttl) * time.Second
	if l.ReleasedAt, err = parseNullTS(rel); err != nil {
		return model.Lease{}, err
	}
	l.ReleaseReason = reason.String
	return l, nil
}

func queryLeases(ctx context.Context, q queryer, where string, args ...any) ([]model.Lease, error) {
	return queryLeaseTable(ctx, q, "fleet_host_leases", where, args...)
}

// table and where are internal SQL constants; only values use parameters.
func queryLeaseTable(ctx context.Context, q queryer, table, where string, args ...any) ([]model.Lease, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+leaseCols+" FROM "+table+" "+where, args...)
	if err != nil {
		return nil, err
	}
	var out []model.Lease
	err = collect(rows, func() error {
		l, err := scanLease(rows)
		if err != nil {
			return err
		}
		out = append(out, l)
		return nil
	})
	return out, err
}

func unreleasedLeases(ctx context.Context, q queryer, hid string) ([]model.Lease, error) {
	return queryLeases(ctx, q, "WHERE hid=? AND released_at IS NULL ORDER BY slot_index", hid)
}

// Older controllers stored the tmux name instead of the systemd unit name.
// Accept those persisted rows without changing their identity or epoch.
func scopeUnit(unit string) string {
	return strings.TrimSuffix(unit, ".scope") + ".scope"
}

// releaseLease moves the lease into fleet_lease_history with its release
// stamp and deletes it from fleet_host_leases. An unresolved launch can still
// fence the slot through availableSeatPredicate.
func releaseLease(ctx context.Context, q queryer, l model.Lease, reason string, now time.Time) (model.Lease, error) {
	rel := now.UTC()
	l.ReleasedAt = &rel
	l.ReleaseReason = reason
	if _, err := q.ExecContext(ctx, `INSERT INTO fleet_lease_history (hid, slot_index, placement_id, epoch, holder, unit,
 acquired_at, heartbeat_at, ttl_s, released_at, release_reason) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		l.Hid, l.SlotIndex, l.PlacementID, l.Epoch, l.Holder, l.Unit, ts(l.AcquiredAt), ts(l.HeartbeatAt),
		int64(l.TTL/time.Second), ts(rel), reason); err != nil {
		return l, err
	}
	_, err := q.ExecContext(ctx, `DELETE FROM fleet_host_leases WHERE hid=? AND slot_index=?`, l.Hid, l.SlotIndex)
	return l, err
}

// Acquire leases the lowest free, non-retired seat on hid to placementID.
// Expiry retires a lease, not its process: an unsettled launch still fences
// its seat until exit/absence reconciliation settles the placement. QUEUED
// and RESERVED have not entered the launch path and do not fence expired seats.
func (s *Store) Acquire(ctx context.Context, hid, placementID, holder, unit string, now time.Time) (model.Lease, error) {
	var out model.Lease
	err := s.withTx(ctx, func(q queryer) error {
		var err error
		out, err = acquireSeat(ctx, q, hid, placementID, holder, unit, now)
		return err
	})
	if err != nil {
		return model.Lease{}, err
	}
	return out, nil
}

// AcquireGang leases one seat per member in ONE transaction (gang
// placement): every member gets its seat or none does. The first member that
// cannot be seated (ErrNoSeat, or any other Acquire refusal) rolls the whole
// transaction back, so a refused gang never holds, and never released, a seat
// it did not take. Leases come back in member order.
func (s *Store) AcquireGang(ctx context.Context, seats []model.GangSeat, now time.Time) ([]model.Lease, error) {
	if len(seats) == 0 {
		return nil, fmt.Errorf("gang: no members: %w", model.ErrConflict)
	}
	var out []model.Lease
	err := s.withTx(ctx, func(q queryer) error {
		out = out[:0]
		for i, g := range seats {
			l, err := acquireSeat(ctx, q, g.Hid, g.PlacementID, g.Holder, g.Unit, now)
			if err != nil {
				return fmt.Errorf("gang member %d: %w", i, err)
			}
			out = append(out, l)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// acquireSeat is the body of Acquire inside the caller's transaction.
func acquireSeat(ctx context.Context, q queryer, hid, placementID, holder, unit string, now time.Time) (model.Lease, error) {
	var out model.Lease
	err := func() error {
		var state string
		err := q.QueryRowContext(ctx, `SELECT state FROM fleet_placements WHERE placement_id=?`, placementID).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("placement %q: %w", placementID, model.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if state != model.PlQueued && state != model.PlReserved {
			return fmt.Errorf("placement %q in %s: %w", placementID, state, model.ErrBadState)
		}
		var held int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM fleet_host_leases WHERE placement_id=?`, placementID).Scan(&held); err != nil {
			return err
		}
		if held > 0 {
			return fmt.Errorf("placement %q already holds a lease: %w", placementID, model.ErrConflict)
		}
		var slot int
		err = q.QueryRowContext(ctx, `SELECT s.slot_index FROM fleet_host_seats s
WHERE s.hid=? AND `+availableSeatPredicate+`
ORDER BY s.slot_index LIMIT 1`, hid).Scan(&slot)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("host %q: %w", hid, model.ErrNoSeat)
		}
		if err != nil {
			return err
		}
		var last sql.NullInt64
		err = q.QueryRowContext(ctx, `SELECT last_epoch FROM fleet_lease_epochs WHERE hid=? AND slot_index=?`, hid, slot).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		epoch := last.Int64 + 1
		if _, err := q.ExecContext(ctx, `INSERT INTO fleet_lease_epochs (hid, slot_index, last_epoch) VALUES (?,?,?)
ON CONFLICT(hid, slot_index) DO UPDATE SET last_epoch=excluded.last_epoch`, hid, slot, epoch); err != nil {
			return err
		}
		ttl := int64(model.LeaseTTL / time.Second)
		if _, err := q.ExecContext(ctx, `INSERT INTO fleet_host_leases (hid, slot_index, placement_id, epoch, holder, unit,
 acquired_at, heartbeat_at, ttl_s) VALUES (?,?,?,?,?,?,?,?,?)`,
			hid, slot, placementID, epoch, holder, unit, ts(now), ts(now), ttl); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE fleet_placements SET state=?, hid=?, slot_index=?, unit=? WHERE placement_id=?`,
			model.PlReserved, hid, slot, unit, placementID); err != nil {
			return err
		}
		out = model.Lease{
			Hid: hid, SlotIndex: slot, PlacementID: placementID, Epoch: epoch, Holder: holder, Unit: unit,
			AcquiredAt: now.UTC(), HeartbeatAt: now.UTC(), TTL: model.LeaseTTL,
		}
		return nil
	}()
	if err != nil {
		return model.Lease{}, err
	}
	return out, nil
}

// Renew records the host heartbeat and renews leases for active units.
func (s *Store) Renew(ctx context.Context, hb agent.Heartbeat, now time.Time) (model.RenewResult, error) {
	res := model.RenewResult{Hid: hb.Hid, At: now.UTC(), Outcomes: []model.RenewOutcome{}}
	err := s.withTx(ctx, func(q queryer) error {
		h, err := getHost(ctx, q, hb.Hid)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET heartbeat_at=?, load1=?, nproc=? WHERE hid=?`,
			ts(now), hb.Load1, hb.NProc, hb.Hid); err != nil {
			return err
		}
		if err := storePressure(ctx, q, hb.Hid, hb.Pressure); err != nil {
			return err
		}
		if h.State == model.HostOffline {
			next := model.HostUnverified
			if h.VerifiedAt != nil {
				next = model.HostActive
			}
			if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET state=?, state_since=?, state_reason=?, state_notify=1 WHERE hid=?`,
				next, ts(now), "heartbeat", hb.Hid); err != nil {
				return err
			}
		}
		leases, err := unreleasedLeases(ctx, q, hb.Hid)
		if err != nil {
			return err
		}
		byUnit := map[string]model.Lease{}
		for _, l := range leases {
			byUnit[scopeUnit(l.Unit)] = l
		}
		// The newest expired lease of each operation still in one of states,
		// with no live lease since.
		expiredIn := func(states ...string) ([]model.Lease, error) {
			args := []any{hb.Hid}
			marks := make([]string, len(states))
			for i, st := range states {
				marks[i] = "?"
				args = append(args, st)
			}
			return queryLeaseTable(ctx, q, "fleet_lease_history", `WHERE hid=? AND release_reason='expired'
AND EXISTS (SELECT 1 FROM fleet_placements p
 WHERE p.placement_id=fleet_lease_history.placement_id
 AND p.hid=fleet_lease_history.hid AND p.unit=fleet_lease_history.unit AND p.state IN (`+strings.Join(marks, ",")+`))
AND NOT EXISTS (SELECT 1 FROM fleet_host_leases l
 WHERE l.placement_id=fleet_lease_history.placement_id)
AND id=(SELECT MAX(h.id) FROM fleet_lease_history h
 WHERE h.hid=fleet_lease_history.hid AND h.placement_id=fleet_lease_history.placement_id)`, args...)
		}
		// Absence is reported only for expired RUNNING operations.
		expired, err := expiredIn(model.PlRunning)
		if err != nil {
			return err
		}
		// Renewal also takes START_UNKNOWN: a launch whose outcome was unknown
		// when its lease lapsed (e.g. across a tailnet blip) and whose unit comes
		// back under the same placement id renews like a RUNNING one, and the API
		// then settles it RUNNING. Without it such a unit read orphan and its seat
		// stayed fenced for good.
		renewable, err := expiredIn(model.PlRunning, model.PlStartUnknown)
		if err != nil {
			return err
		}
		byExpired := map[string]model.Lease{}
		for _, l := range renewable {
			byExpired[scopeUnit(l.Unit)] = l
		}
		listed := map[string]bool{}
		for _, u := range hb.Units {
			if !u.Foreign && !u.Active && u.SubState == "failed" {
				// A scope systemd stopped (RuntimeMaxSec, a kill, OOM) stays loaded
				// as failed until reset-failed, with no process left in it. It is
				// positive evidence the operation ended, so it is NOT counted as
				// listed: an expired or unreleased RUNNING lease on it reads absent
				// and settles. Before, such a job stayed RUNNING forever.
				res.Outcomes = append(res.Outcomes, model.RenewOutcome{Unit: u.Unit, PlacementID: u.PlacementID, Verdict: "ignored", Reason: "failed (read as absent)"})
				continue
			}
			listed[u.Unit] = true
			listed[scopeUnit(u.Unit)] = true
			switch {
			case u.Foreign:
				res.Outcomes = append(res.Outcomes, model.RenewOutcome{Unit: u.Unit, PlacementID: u.PlacementID, Verdict: "foreign", Reason: "not under a placement slice"})
			case !u.Active:
				res.Outcomes = append(res.Outcomes, model.RenewOutcome{Unit: u.Unit, PlacementID: u.PlacementID, Verdict: "ignored", Reason: "inactive"})
			default:
				l, ok := byUnit[u.Unit]
				if !ok {
					l, ok = byUnit[scopeUnit(u.Unit)]
				}
				if !ok {
					expL, expOk := byExpired[scopeUnit(u.Unit)]
					if expOk && u.PlacementID != "" && u.PlacementID == expL.PlacementID {
						// Reconcile this positively identified operation, but do
						// not consume capacity fenced by another operation.
						var slot int
						err := q.QueryRowContext(ctx, `SELECT s.slot_index FROM fleet_host_seats s
WHERE s.hid=? AND `+strings.Replace(availableSeatPredicate,
							"WHERE p.hid=s.hid AND p.state", "WHERE p.placement_id<>? AND p.hid=s.hid AND p.state", 1)+`
ORDER BY (CASE WHEN s.slot_index=? THEN 0 ELSE 1 END), s.slot_index LIMIT 1`, hb.Hid, expL.PlacementID, expL.SlotIndex).Scan(&slot)
						if err != nil && !errors.Is(err, sql.ErrNoRows) {
							return err
						}
						if err == nil {
							var last sql.NullInt64
							err = q.QueryRowContext(ctx, `SELECT last_epoch FROM fleet_lease_epochs WHERE hid=? AND slot_index=?`, hb.Hid, slot).Scan(&last)
							if err != nil && !errors.Is(err, sql.ErrNoRows) {
								return err
							}
							epoch := last.Int64 + 1
							if epoch <= expL.Epoch {
								epoch = expL.Epoch + 1
							}
							if _, err := q.ExecContext(ctx, `INSERT INTO fleet_lease_epochs (hid, slot_index, last_epoch) VALUES (?,?,?)
ON CONFLICT(hid, slot_index) DO UPDATE SET last_epoch=excluded.last_epoch`, hb.Hid, slot, epoch); err != nil {
								return err
							}
							ttl := int64(model.LeaseTTL / time.Second)
							if _, err := q.ExecContext(ctx, `INSERT INTO fleet_host_leases (hid, slot_index, placement_id, epoch, holder, unit,
 acquired_at, heartbeat_at, ttl_s) VALUES (?,?,?,?,?,?,?,?,?)`,
								hb.Hid, slot, expL.PlacementID, epoch, expL.Holder, expL.Unit, ts(expL.AcquiredAt), ts(now), ttl); err != nil {
								return err
							}
							if _, err := q.ExecContext(ctx, `UPDATE fleet_placements SET slot_index=?, hid=? WHERE placement_id=?`, slot, hb.Hid, expL.PlacementID); err != nil {
								return err
							}
							delete(byExpired, scopeUnit(u.Unit))
							res.Outcomes = append(res.Outcomes, model.RenewOutcome{Unit: u.Unit, PlacementID: expL.PlacementID, Verdict: "renewed"})
							continue
						}
					}
					res.Outcomes = append(res.Outcomes, model.RenewOutcome{Unit: u.Unit, PlacementID: u.PlacementID, Verdict: "orphan", Reason: "no unreleased lease for unit"})
					continue
				}
				if u.PlacementID != "" && u.PlacementID != l.PlacementID {
					res.Outcomes = append(res.Outcomes, model.RenewOutcome{Unit: u.Unit, PlacementID: u.PlacementID, Verdict: "denied", Reason: "placement does not match unit"})
					continue
				}
				if _, err := q.ExecContext(ctx, `UPDATE fleet_host_leases SET heartbeat_at=? WHERE hid=? AND slot_index=?`,
					ts(now), l.Hid, l.SlotIndex); err != nil {
					return err
				}
				res.Outcomes = append(res.Outcomes, model.RenewOutcome{Unit: u.Unit, PlacementID: l.PlacementID, Verdict: "renewed"})
			}
		}
		for _, l := range leases {
			if !listed[scopeUnit(l.Unit)] {
				res.Absent = append(res.Absent, l)
			}
		}
		// Expired operations stay fenced. Only a successful inventory may
		// report absence; listed foreign/inactive units are not absence.
		for _, l := range expired {
			if !listed[scopeUnit(l.Unit)] {
				res.Absent = append(res.Absent, l)
			}
		}
		return nil
	})
	if err != nil {
		return model.RenewResult{}, err
	}
	return res, nil
}

// Expire releases every unreleased lease past heartbeat_at+ttl with reason
// "expired". Placement rows are untouched and unresolved launches retain
// their capacity fence even after their lease moves to history.
func (s *Store) Expire(ctx context.Context, now time.Time) ([]model.Lease, error) {
	var out []model.Lease
	err := s.withTx(ctx, func(q queryer) error {
		all, err := queryLeases(ctx, q, "WHERE released_at IS NULL ORDER BY hid, slot_index")
		if err != nil {
			return err
		}
		for _, l := range all {
			if !l.Expired(now) {
				continue
			}
			rl, err := releaseLease(ctx, q, l, "expired", now)
			if err != nil {
				return err
			}
			out = append(out, rl)
		}
		return nil
	})
	return out, err
}
