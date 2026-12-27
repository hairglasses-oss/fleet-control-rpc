package collab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ptTime(t *testing.T, hour int) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		loc = time.FixedZone("PST", -8*3600)
	}
	return time.Date(2026, 11, 19, hour, 15, 0, 0, loc)
}

func TestMatchPeersDedupHazard5AndOvernightWindow(t *testing.T) {
	svc := NewService()
	svc.Now = func() time.Time { return ptTime(t, 5) }

	candidates := []AgentCandidate{
		{Host: "studio-host-2", SessionID: "aaaa1111-1111", Name: "scope-a-lead", Tool: "claude", Status: "active", ProcessID: "101", Inbound: "accept", MailboxEnabled: true, Cwd: "/var/lib/fleet/workspace/repo-a"},
		{Host: "node-2", SessionID: "bbbb2222-2222", Name: "dup-same-pid", Tool: "claude", Status: "active", ProcessID: "101", Inbound: "hold", MailboxEnabled: false},
		{Host: "node-4", SessionID: "deadc1d1-dead", Name: "banned-session", Tool: "agy", Status: "active", ProcessID: "202", Inbound: "accept", MailboxEnabled: true},
		{Host: "node-1", SessionID: "cccc3333-3333", Name: "helper-p", Tool: "claude", Status: "active", ProcessID: "303", Inbound: "accept"},
		{Host: "node-1", SessionID: "dddd4444-4444", Name: "bg-spare-1", Tool: "agy", Status: "active", ProcessID: "304", Inbound: "accept"},
		{Host: "owner-wsl-1", SessionID: "eeee5555-5555", Name: "owner-dev-1-scope-b", Tool: "codex", Status: "active", ProcessID: "405", Inbound: "accept", MailboxEnabled: true, Cwd: "/var/lib/fleet/scope-b"},
		{Host: "owner-host-2", SessionID: "cccc4444-4444", Name: "restricted-u2-scope-a", Tool: "agy", Status: "active", ProcessID: "406", Inbound: "accept", MailboxEnabled: true, Cwd: "/home/user/scope-a"},
		{Host: "owner-host-3", SessionID: "ffff1111-1111", Name: "owner-dev-3-ralph", Tool: "codex", Status: "active", ProcessID: "407", Inbound: "accept", MailboxEnabled: true, Cwd: "/home/user/ralph"},
		{Host: "assoc-observe-wsl", SessionID: "hhhh8888-8888", Name: "assoc-obs", Tool: "codex", Status: "active", ProcessID: "708", Inbound: "accept", MailboxEnabled: true, Cwd: "/var/lib/fleet/scope-b"},
		{Host: "fenced-host-1", SessionID: "ffff6666-6666", Name: "excluded", Tool: "claude", Status: "active", ProcessID: "506", Inbound: "accept", MailboxEnabled: true},
		{Host: "node-3", SessionID: "gggg7777-7777", Name: "ralph-coord", Tool: "agy", Status: "active", ProcessID: "607", Inbound: "accept", MailboxEnabled: false, Cwd: "/var/lib/fleet/ralph"},
	}

	res := svc.MatchPeers(candidates, []string{"scope-a", "scope-b", "ralph"}, true)
	if !res.OvernightOpen {
		t.Fatalf("expected 05:15 PT overnight window open")
	}
	if len(res.RefusedHazard5) != 1 || res.RefusedHazard5[0].CID8 != "deadc1d1" {
		t.Fatalf("expected 1 banned-CID refusal for deadc1d1, got %+v", res.RefusedHazard5)
	}
	if len(res.Peers) != 6 {
		t.Fatalf("expected 6 deduplicated overnight peers (5 studio + assoc-observe-wsl), got %d: %+v", len(res.Peers), res.Peers)
	}
	for _, p := range res.Peers {
		if p.SessionID == "bbbb2222-2222" {
			t.Fatalf("expected lower-score duplicate PID 101 dropped, still present")
		}
		if (p.Host == "owner-wsl-1" || p.Host == "owner-wsl-2" || p.Host == "owner-wsl-3") && p.Transport != "peer-mail" {
			t.Fatalf("expected peer-mail on promoted owner host %s, got %s", p.Host, p.Transport)
		}
		if p.Host == "assoc-observe-wsl" && p.Transport != "non_ssh:offline-manifest" {
			t.Fatalf("expected non_ssh:offline-manifest on assoc-observe-wsl, got %s", p.Transport)
		}
		if p.Host == "fenced-host-1" {
			t.Fatalf("excluded host must not be matched")
		}
	}

	svc.Now = func() time.Time { return ptTime(t, 12) }
	dayRes := svc.MatchPeers(candidates, []string{"scope-a", "scope-b", "ralph"}, true)
	if dayRes.OvernightOpen {
		t.Fatalf("expected 12:15 PT overnight window closed")
	}
	if len(dayRes.Peers) != 5 {
		t.Fatalf("expected 5 studio peers matched during daytime (associate fenced), got %d: %+v", len(dayRes.Peers), dayRes.Peers)
	}
	for _, p := range dayRes.Peers {
		if p.Host == "assoc-observe-wsl" {
			t.Fatalf("assoc-observe-wsl must be fenced outside 00:00-08:00 PT")
		}
	}
}

func TestScrubMessageAndProposeLanesFailClosed(t *testing.T) {
	fakeSK := "sk-" + strings.Repeat("9", 20)
	fakeAge := strings.Join([]string{"AGE", "SECRET", "KEY", "1" + strings.Repeat("Q", 24)}, "-")
	scrubbed := ScrubMessage("Please sync csrf_token=abc12345secret and " + fakeSK + " with " + fakeAge)
	if !strings.HasPrefix(scrubbed, "[NO-ACK-LOOP]") {
		t.Fatalf("missing [NO-ACK-LOOP] prefix: %q", scrubbed)
	}
	for _, leak := range []string{"abc12345secret", "sk-" + strings.Repeat("9", 10), "AGE-SECRET-" + "KEY-1"} {
		if strings.Contains(scrubbed, leak) {
			t.Fatalf("secret leaked in scrubbed output: %q", scrubbed)
		}
	}

	svc := NewService()
	svc.Now = func() time.Time { return ptTime(t, 12) }
	svc.ConflictCheck = func(ctx context.Context, repo string, paths []string) (bool, string, error) {
		if len(paths) > 0 && paths[0] == "conflict.go" {
			return false, "CONFLICT peer=xyz", nil
		}
		if repo == "err-repo" {
			return false, "", errors.New("hg-tier1 down")
		}
		return true, "CLEAR", nil
	}

	lanes := []LaneSpec{
		{ID: "l1", Repo: "repo-a", Paths: []string{"pkg/a.go"}, ScopeCategory: "scope-a", TargetHost: "node-4", TargetSession: "1111aaaa"},
		{ID: "l2", Repo: "repo-a", Paths: []string{"conflict.go"}, ScopeCategory: "scope-b", TargetHost: "node-4"},
		{ID: "l3", Repo: "err-repo", Paths: []string{"pkg/b.go"}, ScopeCategory: "secrets"},
		{ID: "l4", Repo: "repo-a", Paths: []string{"pkg/c.go"}, TargetHost: "node-1", TargetSession: "deadc1d2-1234"},
		{ID: "l5", Repo: "repo-a", Paths: []string{"pkg/d.go"}, TargetHost: "owner-wsl-1"},
		{ID: "l6", Repo: "repo-a", Paths: []string{"pkg/e.go"}, TargetHost: "fenced-host-1"},
	}

	res, err := svc.ProposeLanes(context.Background(), lanes, true)
	if err != nil {
		t.Fatalf("ProposeLanes error: %v", err)
	}
	if res.ClearCount != 2 || res.RefusedCount != 4 {
		t.Fatalf("expected clear=2 refused=4, got clear=%d refused=%d (%+v)", res.ClearCount, res.RefusedCount, res.Lanes)
	}
	if !res.Lanes[0].Eligible || !strings.HasPrefix(res.Lanes[0].Body, "[NO-ACK-LOOP]") {
		t.Fatalf("unexpected l1 result: %+v", res.Lanes[0])
	}
	if res.Lanes[3].RefusalReason != "REFUSED_HAZARD5_BANNED_CID" {
		t.Fatalf("expected banned-CID refusal on l4, got %+v", res.Lanes[3])
	}
	if !res.Lanes[4].Eligible || !res.Lanes[4].AutoSend || res.Lanes[4].Transport != "peer-mail" {
		t.Fatalf("expected promoted studio lane on l5 (owner-wsl-1), got %+v", res.Lanes[4])
	}
	if res.Lanes[5].RefusalReason != "excluded_host" {
		t.Fatalf("expected excluded_host refusal on l6 (fenced-host-1), got %+v", res.Lanes[5])
	}
}

func TestSelfOrganizeRankHostsAndVerifyReceipts(t *testing.T) {
	tmp := t.TempDir()
	psiPath := filepath.Join(tmp, "psi.json")
	allocPath := filepath.Join(tmp, "alloc.json")
	stateDir := filepath.Join(tmp, "state")

	psiJSON := `{"hosts":{"node-1":{"cpu_some":10,"mem_some":2,"io_some":1,"mem_avail_gib":80},"node-2":{"cpu_some":80,"mem_some":25,"io_some":5,"mem_avail_gib":4},"node-4":{"cpu_some":5,"mem_some":1,"io_some":1,"mem_avail_gib":48},"owner-wsl-1":{"cpu_some":4,"mem_some":1,"io_some":1,"mem_avail_gib":24}}}`
	allocJSON := `{"hosts":{"node-5":{"mode":"PARK"}}}`
	if err := os.WriteFile(psiPath, []byte(psiJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allocPath, []byte(allocJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := NewService()
	svc.Now = func() time.Time { return ptTime(t, 4) }
	if err := os.Chtimes(psiPath, svc.Now(), svc.Now()); err != nil {
		t.Fatal(err)
	}
	svc.PSIPath = psiPath
	svc.AllocPath = allocPath
	svc.StateDir = stateDir
	svc.ListSpotHosts = func(ctx context.Context) ([]HostCapacity, error) {
		return []HostCapacity{{Host: "spot-burst-0800", Role: "gcp_spot", Transport: "ssh_spot", Eligible: true, Score: 95}}, nil
	}
	svc.ConflictCheck = func(ctx context.Context, repo string, paths []string) (bool, string, error) {
		return true, "CLEAR", nil
	}
	var sent []string
	svc.Send = func(ctx context.Context, target, body string) (string, bool, error) {
		sent = append(sent, target)
		delivered := !strings.HasPrefix(target, "owner-wsl-1/")
		return "msg-" + strings.ReplaceAll(target, "/", "_"), delivered, nil
	}

	candidates := []AgentCandidate{
		{Host: "node-4", SessionID: "s1111111", Name: "scope-a-node-4", Tool: "claude", Status: "active", ProcessID: "11", Inbound: "accept", MailboxEnabled: true, Cwd: "/srv/scope-a"},
		{Host: "node-2", SessionID: "s2222222", Name: "sops-node-2", Tool: "claude", Status: "active", ProcessID: "22", Inbound: "accept", MailboxEnabled: true, Cwd: "/srv/sops"},
		{Host: "node-5", SessionID: "s5555555", Name: "parked-node-5", Tool: "codex", Status: "active", ProcessID: "55", Inbound: "accept", MailboxEnabled: true},
		{Host: "owner-wsl-1", SessionID: "p9999999", Name: "owner-dev-1-scope-a", Tool: "codex", Status: "active", ProcessID: "99", Inbound: "accept", MailboxEnabled: true},
	}

	res, err := svc.SelfOrganize(context.Background(), candidates, nil, []string{"scope-a"}, nil, true, true)
	if err != nil {
		t.Fatalf("SelfOrganize error: %v", err)
	}
	if len(sent) != 2 || sent[0] != "node-4/s1111111" || sent[1] != "owner-wsl-1/p9999999" {
		t.Fatalf("expected node-4 and promoted owner-wsl-1 live sends (node-2 PSI clamped, node-5 parked), got %+v", sent)
	}
	if len(res.Receipts) != 2 {
		t.Fatalf("expected 2 receipts (node-4 + owner-wsl-1), got %+v", res.Receipts)
	}

	vr, err := svc.VerifyReceipts(nil)
	if err != nil {
		t.Fatalf("VerifyReceipts error: %v", err)
	}
	if vr.WeakestState != "queued" || vr.Count != 2 {
		t.Fatalf("expected weakest_state=queued count=2, got %+v", vr)
	}

	info, err := os.Stat(svc.receiptFilePath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 receipt file, err=%v mode=%v", err, info.Mode().Perm())
	}
}

func TestConflictCheckBindsStructuredResponseToAllPaths(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$#" = 7 ] && [ "$1" = conflict-check ] && [ "$2" = --repo ] && [ "$3" = project ] && [ "$4" = --json ] && [ "$5" = --paths ] && [ "$6" = "a one" ] && [ "$7" = b ] || exit 97
echo "conflict-check: OK" >&2
printf '%s\n' "$RESULT"
exit "$STATUS"
`
	if err := os.WriteFile(filepath.Join(dir, "hg-tier1"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		result, status string
		clear          bool
	}{
		{`{"paths":["b","a one"],"conflicts":[]}`, "0", true},
		{`{"paths":["a one","b"],"conflicts":[{"holder":"peer"}]}`, "0", false},
		{`{"paths":["a one"],"conflicts":[]}`, "0", false},
		{`{"paths":["a one","c"],"conflicts":[]}`, "0", false},
		{`{"paths":["a one","b"],"conflicts":null}`, "0", false},
		{`{"paths":["a one","b"]}`, "0", false},
		{`{"paths":["a one","b"],"conflicts":[]}`, "1", false},
		{"conflict-check: OK", "0", false},
		{"", "0", false},
	} {
		t.Setenv("RESULT", tc.result)
		t.Setenv("STATUS", tc.status)
		clear, detail, err := DefaultTier1ConflictCheck(context.Background(), "project", []string{"a one", "b"})
		if clear != tc.clear || (clear && err != nil) {
			t.Fatalf("result=%s status=%s clear=%v detail=%s err=%v", tc.result, tc.status, clear, detail, err)
		}
	}
}

func TestSelfOrganizeOnlyDispatchesExactEligibleLane(t *testing.T) {
	svc := NewService()
	svc.StateDir = t.TempDir()
	psiPath := filepath.Join(svc.StateDir, "psi.json")
	psi := fmt.Sprintf(`{"schema":"hg-psi-fleet/v1","ts":%[1]d,"stale_s":30,"hosts":{"node-1":{"fresh":true,"psi_ok":true,"cpu_psi_avg10":0,"mem_psi_avg10":0,"io_psi_avg10":0,"mem_avail_pct":60,"record":{"ts":%[1]d}},"node-4":{"fresh":true,"psi_ok":true,"cpu_psi_avg10":0,"mem_psi_avg10":0,"io_psi_avg10":0,"mem_avail_pct":60,"record":{"ts":%[1]d}}}}`, time.Now().Unix())
	if err := os.WriteFile(psiPath, []byte(psi), 0600); err != nil {
		t.Fatal(err)
	}
	svc.PSIPath, svc.AllocPath = psiPath, ""
	svc.ConflictCheck = func(_ context.Context, _ string, paths []string) (bool, string, error) {
		return paths[0] != "busy", "fixture", nil
	}
	candidates := []AgentCandidate{
		{Host: "node-4", SessionID: "beta", Tool: "agy", Inbound: "accept", Address: "node-1/wrong"},
		{Host: "node-1", SessionID: "alpha", Tool: "claude", Inbound: "accept"},
		{Host: "node-4", SessionID: "agy:node-4:31:900", Tool: "agy", Inbound: "accept"},
		{Host: "node-4", SessionID: "held", Tool: "codex", Inbound: "hold", MailboxEnabled: true},
	}
	lanes := []LaneSpec{
		{ID: "busy", Repo: "repo", Paths: []string{"busy"}, TargetHost: "node-1", TargetSession: "alpha"},
		{ID: "exact", Repo: "repo", Paths: []string{"ok"}, TargetHost: "node-4", TargetSession: "beta", Summary: "bounded fixture"},
		{ID: "wrong-host", Repo: "repo", Paths: []string{"ok"}, TargetHost: "node-1", TargetSession: "beta"},
		{ID: "prefix", Repo: "repo", Paths: []string{"ok"}, TargetHost: "node-4", TargetSession: "bet"},
		{ID: "missing-session", Repo: "repo", Paths: []string{"ok"}, TargetHost: "node-4"},
		{ID: "synthetic", Repo: "repo", Paths: []string{"ok"}, TargetHost: "node-4", TargetSession: "agy:node-4:31:900"},
		{ID: "held", Repo: "repo", Paths: []string{"ok"}, TargetHost: "node-4", TargetSession: "held"},
	}
	sends := 0
	svc.Send = func(_ context.Context, to, body string) (string, bool, error) {
		sends++
		if to != "node-4/beta" || body != "[NO-ACK-LOOP] bounded fixture" {
			t.Fatalf("unexpected dispatch %q %q", to, body)
		}
		return "real-message", false, nil
	}
	svc.WakeAGY = func(context.Context, string, string, string) (string, error) {
		t.Fatal("unexpected second transport")
		return "", nil
	}
	for _, apply := range []bool{false, true} {
		r, err := svc.SelfOrganize(context.Background(), candidates, lanes, nil, []string{"node-1", "node-4"}, false, apply)
		if err != nil || len(r.RecruitedPeers) != 1 || r.RecruitedPeers[0].SessionID != "beta" {
			t.Fatalf("plan %+v err=%v", r, err)
		}
		for _, l := range r.Lanes {
			if l.Eligible != (l.ID == "exact") {
				t.Errorf("unexpected lane eligibility %+v", l)
			}
		}
		if apply {
			if len(r.Receipts) != 1 || r.Receipts[0].LaneID != "exact" || r.Receipts[0].WeakestState != "queued" || sends != 1 {
				t.Fatalf("apply %+v sends=%d", r, sends)
			}
		} else if sends != 0 || len(r.Receipts) != 0 {
			t.Fatal("dry run sent a message")
		}
	}
	for _, id := range []string{"", "agywake-node-4-beta-42", "offline-node-4-beta-42"} {
		svc.Send = func(context.Context, string, string) (string, bool, error) { return id, true, nil }
		r, err := svc.SelfOrganize(context.Background(), candidates, lanes, nil, []string{"node-1", "node-4"}, false, true)
		if err != nil || len(r.Receipts) != 1 || r.Receipts[0].Queued || r.Receipts[0].Delivered || r.Receipts[0].MsgID != "" {
			t.Fatalf("invented receipt: %+v %v", r, err)
		}
	}
	svc.Send = func(context.Context, string, string) (string, bool, error) {
		return "", false, errors.New("timeout after submission")
	}
	r, err := svc.SelfOrganize(context.Background(), candidates, lanes, nil, []string{"node-1", "node-4"}, false, true)
	if err != nil || len(r.Receipts) != 1 || r.Receipts[0].Queued || r.Receipts[0].Error == "" {
		t.Fatalf("ambiguous send: %+v %v", r, err)
	}
}

func TestHistoricalOfflineReceiptIsUnverified(t *testing.T) {
	s := NewService()
	s.StateDir = t.TempDir()
	data := `{"offline-node-8-demo-42":{"host":"node-8","target":"node-8/demo","msg_id":"offline-node-8-demo-42","queued":true,"weakest_state":"queued"}}`
	if err := os.WriteFile(s.receiptFilePath(), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := s.VerifyReceipts([]string{"offline-node-8-demo-42"})
	if err != nil || result.Count != 1 || result.Receipts[0].Queued || result.WeakestState != "failed" || result.Receipts[0].Error == "" {
		t.Fatalf("legacy offline receipt: %+v %v", result, err)
	}
}

func TestRankHostsIncludesNode10(t *testing.T) {
	tmp := t.TempDir()
	psiPath := filepath.Join(tmp, "psi.json")
	psiJSON := `{"hosts":{"node-10":{"cpu_some":3,"mem_some":1,"io_some":1,"mem_avail_gib":48}}}`
	if err := os.WriteFile(psiPath, []byte(psiJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := NewService()
	svc.Now = func() time.Time { return ptTime(t, 12) }
	if err := os.Chtimes(psiPath, svc.Now(), svc.Now()); err != nil {
		t.Fatal(err)
	}
	svc.PSIPath = psiPath
	svc.AllocPath = filepath.Join(tmp, "missing-alloc.json")
	svc.ListSpotHosts = func(context.Context) ([]HostCapacity, error) { return nil, nil }

	canon, role := CanonicalHostAndRole("studio-host-10")
	if canon != "node-10" || role != "studio" {
		t.Fatalf("CanonicalHostAndRole(studio-host-10) = (%q, %q), want (node-10, studio)", canon, role)
	}
	ranked := svc.RankHosts(context.Background(), nil, false)
	found := false
	for _, h := range ranked {
		if h.Host == "node-10" {
			found = true
			if !h.Eligible || h.Role != "studio" {
				t.Fatalf("expected node-10 eligible studio host, got %+v", h)
			}
		}
	}
	if !found {
		t.Fatalf("expected node-10 in default RankHosts discovery, got %+v", ranked)
	}
}
