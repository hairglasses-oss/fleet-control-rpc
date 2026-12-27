package collab

import (
	"context"
	"testing"
	"time"
)

func TestWorkloadReadinessUnknown(t *testing.T) {
	svc := NewService()
	svc.StateDir = t.TempDir()
	svc.Now = func() time.Time { return time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC) }
	svc.ListSpotHosts = func(context.Context) ([]HostCapacity, error) { return nil, nil }
	svc.Send = func(context.Context, string, string) (string, bool, error) {
		t.Fatal("strict recruitment attempted delivery")
		return "", false, nil
	}
	rows := []AgentCandidate{
		{Host: "node-4", SessionID: "native-receiver", Name: "test peer", Tool: "claude", Status: "idle", Inbound: "accept", ProcessID: "12"},
		{Host: "node-6", SessionID: "codex-receiver", Name: "test peer", Tool: "codex", Status: "active", MailboxEnabled: true, ProcessID: "34"},
	}
	for _, strict := range []bool{false, true} {
		svc.RequireKnownWorkloadReadiness = strict
		result := svc.MatchPeers(rows, nil, false)
		if len(result.Peers) != len(rows) {
			t.Fatalf("lost route evidence: %+v", result)
		}
		for _, peer := range result.Peers {
			if peer.WorkloadReadiness != "unknown" || peer.Eligible == strict {
				t.Fatalf("strict=%v: %+v", strict, peer)
			}
			if strict && peer.RefusalReason != "recipient_workload_readiness_unknown" {
				t.Fatalf("unexplained deferral: %+v", peer)
			}
		}
	}
	result, err := svc.SelfOrganize(context.Background(), rows, nil, nil, []string{"node-4"}, false, true)
	if err != nil || result.ReadinessDeferred != 1 || len(result.RecruitedPeers) != 0 || len(result.Receipts) != 0 {
		t.Fatalf("strict scoped recruitment: %+v %v", result, err)
	}
}
