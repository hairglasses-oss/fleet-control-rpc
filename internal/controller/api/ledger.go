package api

import (
	"context"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/ledger"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// endPlacement releases the placement's lease and ends the placement, then
// writes its fleet_ledger row. The row is written only when the release took
// effect, so a placement that was already terminal (and so already has its row)
// or that could not be ended gets none from here. A failing InsertLedger is
// logged and otherwise ignored: the ledger is observability, not control.
//
// snap is the host snapshot the placement was decided on; fallback is the
// caller's copy of the placement, used only when it cannot be re-read.
func (s *Server) endPlacement(ctx context.Context, id, reason string, exitCode *int, snap *model.HostSnapshot, fallback *model.Placement) error {
	at := s.now()
	if err := s.Store.Release(ctx, id, reason, exitCode, at); err != nil {
		return err
	}
	s.writeLedger(ctx, id, snap, fallback, at)
	return nil
}

func (s *Server) endPlacementPreempted(ctx context.Context, id, preemptedBy string, snap *model.HostSnapshot, fallback *model.Placement) error {
	at := s.now()
	if err := s.Store.Release(ctx, id, "preempted", nil, at); err != nil {
		return err
	}
	p, err := s.Store.Placement(ctx, id)
	if err != nil {
		if fallback == nil {
			s.logf("ledger %s: placement unreadable, no row written: %v", id, err)
			return nil
		}
		p = *fallback
	}
	row := ledger.RowFor(p, snap, at)
	row.Preempted = true
	row.PreemptedBy = &preemptedBy
	if err := s.Store.InsertLedger(ctx, row); err != nil {
		s.logf("ledger %s: insert preempted: %v", id, err)
	}
	return nil
}

func (s *Server) writeLedger(ctx context.Context, id string, snap *model.HostSnapshot, fallback *model.Placement, at time.Time) {
	p, err := s.Store.Placement(ctx, id)
	if err != nil {
		if fallback == nil {
			s.logf("ledger %s: placement unreadable, no row written: %v", id, err)
			return
		}
		s.logf("ledger %s: re-read placement: %v (using the in-memory copy)", id, err)
		p = *fallback
	}
	if err := s.Store.InsertLedger(ctx, ledger.RowFor(p, snap, at)); err != nil {
		s.logf("ledger %s: insert: %v", id, err)
	}
}

// snapshotOf reads the current snapshot of one host for a release that has no
// decision snapshot at hand (a heartbeat noticing an absent unit). Labels are
// then as of now rather than as of placement; nil when unreadable.
func (s *Server) snapshotOf(ctx context.Context, hid string) *model.HostSnapshot {
	sn, err := s.Store.Snapshot(ctx, hid)
	if err != nil {
		return nil
	}
	return &sn
}
