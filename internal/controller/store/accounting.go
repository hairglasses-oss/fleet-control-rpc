package store

import (
	"context"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

// RecordUsage only fills unknown final counters. Host and unit identity must
// match a terminal placement; a heartbeat never settles a running operation
// merely because it carries accounting. Repeated reports are harmless.
func (s *Store) RecordUsage(ctx context.Context, hid string, usage []agent.FinalUsage) error {
	for _, u := range usage {
		if err := agent.ValidateFinalUsage(u); err != nil {
			return err
		}
	}
	return s.withTx(ctx, func(q queryer) error {
		for _, u := range usage {
			_, err := q.ExecContext(ctx, `UPDATE fleet_ledger SET
 cpu_s=COALESCE(cpu_s,?), peak_rss_bytes=COALESCE(peak_rss_bytes,?), io_bytes=COALESCE(io_bytes,?)
WHERE placement_id=? AND hid=? AND EXISTS (
 SELECT 1 FROM fleet_placements p WHERE p.placement_id=fleet_ledger.placement_id AND p.hid=?
 AND (p.unit=? OR p.unit=?) AND p.state IN ('EXITED','FAILED','PREEMPTED','CANCELLED'))`,
				nullF(u.CPUSeconds), nullI64(u.PeakRSSBytes), nullI64(u.IOBytes), u.PlacementID, hid, hid, u.Unit, u.Unit[:len(u.Unit)-len(".scope")])
			if err != nil {
				return err
			}
		}
		return nil
	})
}
