package collab_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/collab"
)

func TestObservedHostCapacity(t *testing.T) {
	now := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		host       string
		running    bool
		haveSample bool
		fresh      bool
		frozen     bool
		psiOK      bool
		cpu        float64
		want       bool
	}{
		{name: "explicit stopped spot", host: "cloud-2", haveSample: true, fresh: true, psiOK: true},
		{name: "running spot without sample", host: "cloud-3", running: true},
		{name: "running spot with observed idle kernel", host: "cloud-3", running: true, haveSample: true, fresh: true, psiOK: true, want: true},
		{name: "studio without sample", host: "node-4"},
		{name: "studio with fresh measured pressure", host: "node-4", haveSample: true, fresh: true, psiOK: true, cpu: 80},
		{name: "studio fresh idle kernel", host: "node-4", haveSample: true, fresh: true, psiOK: true, cpu: 2, want: true},
		{name: "stale kernel sample", host: "node-4", haveSample: true, psiOK: true},
		{name: "stopped snapshot publisher", host: "node-4", haveSample: true, fresh: true, frozen: true, psiOK: true},
		{name: "unavailable kernel psi", host: "node-4", haveSample: true, fresh: true},
		{name: "promoted owner wsl idle kernel", host: "owner-wsl-3", haveSample: true, fresh: true, psiOK: true, want: true},
		{name: "promoted owner-dev-2 wsl idle kernel", host: "owner-wsl-2", haveSample: true, fresh: true, psiOK: true, want: true},
		{name: "promoted owner-dev-1 wsl idle kernel", host: "owner-wsl-1", haveSample: true, fresh: true, psiOK: true, want: true},
		{name: "overnight associate without compute", host: "assoc-observe-wsl", haveSample: true, fresh: true, psiOK: true},
		{name: "excluded host refused", host: "fenced-host-1", haveSample: true, fresh: true, psiOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			s := collab.NewService()
			s.Now = func() time.Time { return now }
			s.AllocPath = filepath.Join(tmp, "no-alloc")
			s.PSIPath = filepath.Join(tmp, "psi.json")
			s.ListSpotHosts = func(context.Context) ([]collab.HostCapacity, error) {
				if tt.running {
					return []collab.HostCapacity{{Host: tt.host, Eligible: true}}, nil
				}
				return nil, nil
			}
			stamp := now
			if tt.frozen {
				stamp = stamp.Add(-time.Hour)
			}
			hosts := map[string]any{}
			if tt.haveSample {
				hosts[tt.host] = map[string]any{"fresh": tt.fresh, "psi_ok": tt.psiOK, "mem_avail_pct": 60, "record_age_s": 0, "cpu_psi_avg10": tt.cpu, "mem_psi_avg10": 0, "io_psi_avg10": 0, "record": map[string]any{"ts": stamp.Unix()}}
			}
			data, err := json.Marshal(map[string]any{"schema": "hg-psi-fleet/v1", "ts": stamp.Unix(), "stale_s": 30, "hosts": hosts})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.PSIPath, data, 0600); err != nil {
				t.Fatal(err)
			}
			rows := s.RankHosts(context.Background(), []string{tt.host}, true)
			if len(rows) != 1 {
				t.Fatalf("got %d capacity rows", len(rows))
			}
			got := rows[0]
			if got.Eligible != tt.want || !got.Eligible && (got.Score >= 0 || got.RefusalReason == "") || got.Eligible && got.CPUSome != tt.cpu {
				t.Fatalf("host=%s eligible=%t score=%d reason=%q cpu=%g; want eligible=%t observed_cpu=%g", got.Host, got.Eligible, got.Score, got.RefusalReason, got.CPUSome, tt.want, tt.cpu)
			}
		})
	}
}
