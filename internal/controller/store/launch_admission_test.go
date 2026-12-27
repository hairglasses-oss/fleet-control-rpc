package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestReservedLaunchRequiresCurrentMatchingLease(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"valid", "missing", "expired unswept", "expired reused", "wrong host", "wrong slot", "wrong unit"} {
		t.Run(scenario, func(t *testing.T) {
			s := newStore(t)
			activeHost(t, s, "node-1", 1)
			mustCreate(t, s, "old", model.PlQueued, t0)
			if _, err := s.Acquire(ctx, "node-1", "old", "h", "job-old.scope", t0); err != nil {
				t.Fatal(err)
			}
			now := t0.Add(time.Second)
			switch scenario {
			case "missing":
				if _, err := s.DB().Exec(`DELETE FROM fleet_host_leases WHERE placement_id='old'`); err != nil {
					t.Fatal(err)
				}
			case "expired unswept", "expired reused":
				now = t0.Add(model.LeaseTTL + time.Second)
				if scenario == "expired reused" {
					if _, err := s.Expire(ctx, now); err != nil {
						t.Fatal(err)
					}
					lease := mustAcquire(t, s, "node-1", "new", now)
					if lease.SlotIndex != 0 || lease.Epoch != 2 {
						t.Fatalf("replacement lease %+v", lease)
					}
				}
			case "wrong host", "wrong slot", "wrong unit":
				query := map[string]string{
					"wrong host": `UPDATE fleet_placements SET hid='different' WHERE placement_id='old'`,
					"wrong slot": `UPDATE fleet_placements SET slot_index=1 WHERE placement_id='old'`,
					"wrong unit": `UPDATE fleet_placements SET unit='job-foreign.scope' WHERE placement_id='old'`,
				}[scenario]
				if _, err := s.DB().Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			err := s.SetPlacementState(ctx, "old", model.PlLaunching, now, nil)
			p, readErr := s.Placement(ctx, "old")
			if readErr != nil {
				t.Fatal(readErr)
			}
			if scenario == "valid" {
				if err != nil || p.State != model.PlLaunching {
					t.Fatalf("valid launch %+v: %v", p, err)
				}
			} else if !errors.Is(err, model.ErrEpochFenced) || p.State != model.PlReserved {
				t.Fatalf("fenced launch changed placement: state=%s err=%v", p.State, err)
			}
		})
	}
}
