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

const (
	sliceListKey = "systemctl --user list-units --all --plain --no-legend --output=json agent-agent_*.slice agent-job_*.slice"
	sliceShowKey = "systemctl --user show agent-job_test_job.slice -p Id,TasksCurrent,CPUUsageNSec,MemoryPeak,IOReadBytes,IOWriteBytes"
)

// TestFinalUsageFailedScopeIsNotLive: a launch scope systemd stopped at
// RuntimeMaxSec stays listed as failed. Its empty slice still yields final
// usage; an active scope still blocks it.
func TestFinalUsageFailedScopeIsNotLive(t *testing.T) {
	runner := &FakeRunner{Script: map[string]fakeResp{
		sliceListKey: {out: []byte(`[{"unit":"agent-job_test_job.slice"}]`)},
		sliceShowKey: {out: []byte("Id=agent-job_test_job.slice\nTasksCurrent=0\nCPUUsageNSec=1000000000\nMemoryPeak=1\nIOReadBytes=0\nIOWriteBytes=0\n")},
	}}
	failed := []UnitState{{Unit: "job-test-job.scope", Kind: KindJob, PlacementID: "test-job", Active: false, SubState: "failed"}}
	if u, err := ListFinalUsage(context.Background(), runner, failed); err != nil || len(u) != 1 || u[0].PlacementID != "test-job" {
		t.Fatalf("failed scope blocked final usage: %+v %v", u, err)
	}
	active := []UnitState{{Unit: "job-test-job.scope", Kind: KindJob, PlacementID: "test-job", Active: true}}
	if u, err := ListFinalUsage(context.Background(), runner, active); err != nil || len(u) != 0 {
		t.Fatalf("active scope gave final usage: %+v %v", u, err)
	}
}

// TestHeartbeatSendsHeldReceiptWithoutUsage: a receipt with no final usage
// (its slice is gone) is sent without usage once ReceiptUsageWait has passed
// since it ended, and a younger one keeps waiting. Observed:
// a receipt from 2:30 AM PST was still unsent at 8:33 PM PST.
func TestHeartbeatSendsHeldReceiptWithoutUsage(t *testing.T) {
	runner := emptyUnitsRunner()
	runner.Script[sliceListKey] = fakeResp{out: []byte(`[]`)}
	a := newAgent(t, runner, sampleReport())
	if err := os.WriteFile(a.LoadavgPath, []byte("0 0 0"), 0o600); err != nil {
		t.Fatal(err)
	}
	spool := filepath.Join(a.StateDir, "job-exits")
	for id, ended := range map[string]time.Time{"old-job": fixedNow.Add(-ReceiptUsageWait), "new-job": fixedNow.Add(-30 * time.Second)} {
		r := accounting.ExitReceipt{Schema: accounting.ExitSchema, PlacementID: id, Unit: "job-" + id + ".scope", StartedAt: ended.Add(-time.Minute), EndedAt: ended, ExitCode: 129}
		if err := accounting.WriteReceipt(spool, r); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hb Heartbeat
		if err := json.NewDecoder(r.Body).Decode(&hb); err != nil {
			t.Error(err)
		}
		if len(hb.JobExits) != 1 || hb.JobExits[0].PlacementID != "old-job" || hb.JobExits[0].CPUSeconds != nil {
			t.Errorf("want only old-job without usage, got %+v", hb.JobExits)
		}
		_, _ = w.Write([]byte(`{"job_exit_acknowledged":["old-job"]}`))
	}))
	defer server.Close()
	a.Client = &Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := a.TickHeartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := accounting.ReadReceipts(spool)
	if len(got) != 1 || got[0].PlacementID != "new-job" {
		t.Fatalf("spool after ack: %+v", got)
	}
}

// TestHeartbeatReceiptCarriesScopeResult: a job scope systemd stopped at
// RuntimeMaxSec is listed failed with Result=timeout; its receipt goes out
// with scope_result "timeout" so the controller records end_reason
// max_runtime (ops probe on node-4, placement 01arz3ndektsv).
func TestHeartbeatReceiptCarriesScopeResult(t *testing.T) {
	runner := &FakeRunner{Script: map[string]fakeResp{
		listUnitsKey: {out: []byte(`[{"unit":"job-test-job.scope","load":"loaded","active":"failed","sub":"failed","description":"d"}]`)},
		"systemctl --user show -p Id,Slice,Result job-test-job.scope": {out: []byte("Id=job-test-job.scope\nSlice=agent-job_test_job.slice\nResult=timeout\n")},
		sliceListKey: {out: []byte(`[{"unit":"agent-job_test_job.slice"}]`)},
		sliceShowKey: {out: []byte("Id=agent-job_test_job.slice\nTasksCurrent=0\nCPUUsageNSec=1000000000\nMemoryPeak=1\nIOReadBytes=0\nIOWriteBytes=0\n")},
	}}
	a := newAgent(t, runner, sampleReport())
	if err := os.WriteFile(a.LoadavgPath, []byte("0 0 0"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := accounting.ExitReceipt{
		Schema: accounting.ExitSchema, PlacementID: "test-job", Unit: "job-test-job.scope",
		StartedAt: fixedNow.Add(-2 * time.Minute), EndedAt: fixedNow.Add(-time.Minute), ExitCode: 129, Signal: "SIGHUP",
	}
	if err := accounting.WriteReceipt(filepath.Join(a.StateDir, "job-exits"), r); err != nil {
		t.Fatal(err)
	}
	hb, err := a.TickHeartbeat(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(hb.JobExits) != 1 || hb.JobExits[0].ScopeResult != "timeout" || hb.JobExits[0].Signal != "SIGHUP" {
		t.Fatalf("job exits %+v", hb.JobExits)
	}
}
