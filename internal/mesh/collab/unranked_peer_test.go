package collab

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh"
)

func TestUnrankedPeerRequiresPositiveEvidence(t *testing.T) {
	ranks := map[string]HostCapacity{
		"node-4":              {Host: "node-4", Role: mesh.RoleStudio, Eligible: true},
		"node-5":              {Host: "node-5", Role: mesh.RoleStudio, RefusalReason: "alloc_parked"},
		"owner-wsl-2":         {Host: "owner-wsl-2", Role: mesh.RoleStudio, Eligible: true},
		"owner-wsl-1":         {Host: "owner-wsl-1", Role: mesh.RoleStudio, RefusalReason: "capacity_sample_missing"},
		"assoc-consented-wsl": {Host: "assoc-consented-wsl", Role: mesh.RoleAssociateConsented, RefusalReason: "associate_planning_only"},
		"assoc-observe-wsl":   {Host: "assoc-observe-wsl", Role: mesh.RoleAssociateObserveOnly, RefusalReason: "associate_daytime_fenced"},
		"fenced-host-1":       {Host: "fenced-host-1", Role: mesh.RoleExcluded, RefusalReason: "excluded_host"},
	}
	for _, tc := range []struct {
		host string
		want bool
	}{{"cloud-2", false}, {"node-4", true}, {"node-5", false}, {"owner-wsl-2", true}, {"owner-wsl-1", false}, {"assoc-consented-wsl", true}, {"assoc-observe-wsl", false}, {"fenced-host-1", false}} {
		host, role := CanonicalHostAndRole(tc.host)
		peer := MatchedPeer{Host: host, Role: role, Eligible: true}
		if got := eligibleRankedPeer(peer, ranks); got != tc.want {
			t.Errorf("%s: admitted=%t, want %t", host, got, tc.want)
		}
	}
}

func TestSelfOrganizeOmittedSpotAndUnrankedOwnerWithoutPSI(t *testing.T) {
	s := NewService()
	s.Now = func() time.Time { return time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC) }
	s.StateDir = t.TempDir()
	s.PSIPath = filepath.Join(s.StateDir, "absent-psi")
	s.AllocPath = filepath.Join(s.StateDir, "absent-alloc")
	s.ListSpotHosts = func(context.Context) ([]HostCapacity, error) { return nil, nil }
	s.Send = func(context.Context, string, string) (string, bool, error) {
		t.Fatal("unexpected live send")
		return "", false, nil
	}
	s.WakeAGY = func(context.Context, string, string, string) (string, error) {
		t.Fatal("unexpected AGY wake")
		return "", nil
	}
	candidates := []AgentCandidate{
		{Host: "cloud-2", SessionID: "spot-session", Tool: "agy", Status: "active", ProcessID: "12", Inbound: "accept", MailboxEnabled: true},
		{Host: "owner-wsl-1", SessionID: "unranked-session", Tool: "codex", Status: "active", ProcessID: "34", Inbound: "accept", MailboxEnabled: true},
	}
	result, err := s.SelfOrganize(context.Background(), candidates, nil, nil, nil, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Receipts) != 0 {
		t.Errorf("expected no deliveries without capacity evidence, got %+v", result.Receipts)
	}
	if len(result.RecruitedPeers) != 0 {
		t.Errorf("unranked hosts must not be recruited without PSI evidence: %+v", result.RecruitedPeers)
	}
}
