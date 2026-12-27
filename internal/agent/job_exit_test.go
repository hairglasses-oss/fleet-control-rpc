package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
)

func TestHeartbeatJobExitRetriesUntilAcknowledged(t *testing.T) {
	runner := emptyUnitsRunner()
	runner.Script["systemctl --user list-units --all --plain --no-legend --output=json agent-agent_*.slice agent-job_*.slice"] = fakeResp{out: []byte(`[{"unit":"agent-job_test_job.slice"}]`)}
	show := "systemctl --user show agent-job_test_job.slice -p Id,TasksCurrent,CPUUsageNSec,MemoryPeak,IOReadBytes,IOWriteBytes"
	runner.Script[show] = fakeResp{out: []byte("Id=agent-job_test_job.slice\nTasksCurrent=0\nCPUUsageNSec=2000000000\nMemoryPeak=4096\nIOReadBytes=20\nIOWriteBytes=30\n")}
	a := newAgent(t, runner, sampleReport())
	if err := os.WriteFile(a.LoadavgPath, []byte("0 0 0"), 0o600); err != nil {
		t.Fatal(err)
	}
	receipt := accounting.ExitReceipt{Schema: accounting.ExitSchema, PlacementID: "test-job", Unit: "job-test-job.scope", StartedAt: fixedNow.Add(-time.Minute), EndedAt: fixedNow, ExitCode: 9}
	spool := filepath.Join(a.StateDir, "job-exits")
	if err := accounting.WriteReceipt(spool, receipt); err != nil {
		t.Fatal(err)
	}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hb Heartbeat
		if err := json.NewDecoder(r.Body).Decode(&hb); err != nil {
			t.Error(err)
		}
		if len(hb.JobExits) != 1 || hb.JobExits[0].ExitCode != 9 || hb.JobExits[0].CPUSeconds == nil || *hb.JobExits[0].CPUSeconds != 2 {
			t.Errorf("receipt lost %+v", hb.JobExits)
		}
		calls++
		if calls == 1 {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(200)
			if calls > 2 {
				_, _ = w.Write([]byte(`{"job_exit_acknowledged":["test-job"]}`))
			}
		}
	}))
	defer server.Close()
	a.Client = &Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := a.TickHeartbeat(context.Background()); err == nil {
		t.Fatal("missing transport error")
	}
	if got, _ := accounting.ReadReceipts(spool); len(got) != 1 {
		t.Fatal("unacknowledged receipt removed")
	}
	if _, err := a.TickHeartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := accounting.ReadReceipts(spool); len(got) != 1 {
		t.Fatal("legacy 2xx discarded receipt")
	}
	if _, err := a.TickHeartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := accounting.ReadReceipts(spool); len(got) != 0 {
		t.Fatal("acknowledged receipt not removed")
	}
}
