package store

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/ledger"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// A low-CPU always-on host must not acquire a battery surcharge while running
// and lose it when the same operation's terminal ledger row is written.
func TestLivePricingMatchesTerminalHostRate(t *testing.T) {
	for _, host := range []string{"alwayson", "mobile", ""} {
		t.Run("host="+host, func(t *testing.T) {
			ctx := context.Background()
			s := newStore(t)
			activeHost(t, s, "node-1", 1)
			labels := []probe.Label{obs("cpu", "low"), obs("mem", "m"), obs("gpu", "none")}
			if host != "" {
				labels = append(labels, obs("host", host))
			}
			if err := s.ApplyHostReport(ctx, report("node-1", model.TagAgentHost, 1, t0, labels...), t0); err != nil {
				t.Fatal(err)
			}
			mustAcquire(t, s, "node-1", "priced", t0)
			if _, err := s.DB().Exec(`UPDATE fleet_placements SET state='RUNNING',started_at=? WHERE placement_id='priced'`, ts(t0)); err != nil {
				t.Fatal(err)
			}
			now := t0.Add(time.Hour)
			// This is a fixture-native cumulative zero-dollar observation, not
			// a substitution for an unavailable provider reading.
			if _, err := s.DB().Exec(`INSERT INTO fleet_provider_spend
 (placement_id,provider,account_slot,session_id,observed_at,usd,source)
 VALUES ('priced','fixture','fixture','fixture',?,0,'fixture')`, ts(now)); err != nil {
				t.Fatal(err)
			}
			metrics, err := s.AccountingMetrics(ctx, now)
			if err != nil || len(metrics.Sessions) != 1 || metrics.Sessions[0].USDHour == nil {
				t.Fatalf("live pricing unavailable: %+v %v", metrics.Sessions, err)
			}
			snap, err := s.Snapshot(ctx, "node-1")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Release(ctx, "priced", "exited", nil, now); err != nil {
				t.Fatal(err)
			}
			p, err := s.Placement(ctx, "priced")
			if err != nil {
				t.Fatal(err)
			}
			terminal := ledger.RowFor(p, &snap, now)
			if terminal.HostRateUSDH == nil || math.Abs(*metrics.Sessions[0].USDHour-*terminal.HostRateUSDH) > 1e-9 {
				t.Fatalf("live=%v terminal=%v", metrics.Sessions[0].USDHour, terminal.HostRateUSDH)
			}
			want := ledger.RateLow
			if host == "alwayson" {
				want = ledger.RateStdL
			}
			if math.Abs(*terminal.HostRateUSDH-want) > 1e-9 {
				t.Fatalf("rate=%v want=%v", *terminal.HostRateUSDH, want)
			}
			// A terminal dollar total requires a final provider observation;
			// keep the earlier live reading cumulative until settlement.
			if _, err := s.DB().Exec(`UPDATE fleet_provider_spend SET final=1 WHERE placement_id='priced'`); err != nil {
				t.Fatal(err)
			}
			if err := s.InsertLedger(ctx, terminal); err != nil {
				t.Fatal(err)
			}
			settled, err := s.AccountingMetrics(ctx, now)
			if err != nil || len(settled.Sessions) != 1 || settled.Sessions[0].USDHour == nil || math.Abs(*settled.Sessions[0].USDHour-*metrics.Sessions[0].USDHour) > 1e-9 {
				t.Fatalf("terminal scrape changed pricing: %+v err=%v", settled.Sessions, err)
			}
		})
	}
}
