package discover

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestAgyDiscoversPresenceAndTmuxPane(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(10, 1, "bash", "1", "/tmp")
	fp.add(501, 10, "agy-real", "22", "/var/lib/fleet/workspace", "/var/lib/fleet/.local/bin/agy-real")
	fdDir := filepath.Join(fp.root, strconv.Itoa(501), "fd")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockTarget := filepath.Join(t.TempDir(), "presence", "00000000-0000-4000-b000-000000009028.lock")
	if err := os.Symlink(lockTarget, filepath.Join(fdDir, "19")); err != nil {
		t.Fatal(err)
	}

	fp.add(502, 1, "agy", "23", "/tmp", "/var/lib/fleet/.local/bin/agy", "-p", "/quota")

	panes := map[int]string{10: "NODE-2_agy_studio:0.0"}
	now := time.Date(2026, 11, 12, 16, 40, 0, 0, time.UTC)
	live, skipped, err := Agy(AgyOptions{Proc: Proc{Root: fp.root}, Panes: panes, Host: "studio-host-2"}, now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(skipped) != 0 {
		t.Fatalf("unexpected skipped: %+v", skipped)
	}
	if len(live) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(live), live)
	}
	got := live[0]
	if got.Tool != ToolAgy {
		t.Fatalf("tool=%q, want %q", got.Tool, ToolAgy)
	}
	if got.SessionID != "agy:studio-host-2:00000000-0000-4000-b000-000000009028" {
		t.Fatalf("session_id=%q", got.SessionID)
	}
	if got.ThreadID != "00000000-0000-4000-b000-000000009028" || got.IdentitySource != "native_presence_lock" || got.ProcessID != "agy:studio-host-2:501:22" {
		t.Fatalf("identity=%+v", got)
	}
	if got.Inbox != InboxTmux || got.Tmux != "NODE-2_agy_studio:0.0" || got.Name != "NODE-2_agy_studio" {
		t.Fatalf("tmux=%+v", got)
	}
	fp.add(601, 501, "fleet-mesh", "24", "/var/lib/fleet/workspace", "/var/lib/fleet/.local/bin/fleet-mesh", "mcp")
	sid, sname := SelfSessionFrom(t.TempDir(), Proc{Root: fp.root}, 601)
	if sid != "00000000-0000-4000-b000-000000009028" || sname != "agy-00000000" {
		t.Fatalf("self=%q %q", sid, sname)
	}
}

func TestAgyDiscoversUnlinkedDeletedPresenceLock(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(701, 1, "agy-real", "25", "/var/lib/fleet/workspace", "/var/lib/fleet/.local/bin/agy-real")
	fdDir := filepath.Join(fp.root, strconv.Itoa(701), "fd")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	deletedTarget := filepath.Join(t.TempDir(), "presence", "00000000-0000-4000-8000-000000009054.lock (deleted)")
	if err := os.Symlink(deletedTarget, filepath.Join(fdDir, "21")); err != nil {
		t.Fatal(err)
	}

	cid := AgyPresenceUUID(Proc{Root: fp.root}, 701)
	if cid != "00000000-0000-4000-8000-000000009054" {
		t.Fatalf("AgyPresenceUUID got %q, want %q", cid, "00000000-0000-4000-8000-000000009054")
	}

	now := time.Date(2026, 11, 19, 3, 30, 0, 0, time.UTC)
	live, skipped, err := Agy(AgyOptions{Proc: Proc{Root: fp.root}, Host: "studio-host-6"}, now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(skipped) != 0 {
		t.Fatalf("unexpected skipped: %+v", skipped)
	}
	if len(live) != 1 {
		t.Fatalf("got %d rows, want 1", len(live))
	}
	if live[0].ThreadID != "00000000-0000-4000-8000-000000009054" {
		t.Fatalf("ThreadID got %q", live[0].ThreadID)
	}
	if live[0].IdentitySource != "native_presence_lock" {
		t.Fatalf("IdentitySource got %q", live[0].IdentitySource)
	}
}

func TestRunIncludesAgyWhenPresent(t *testing.T) {
	fp := newFakeProc(t)
	reg := t.TempDir()
	fp.add(401, 1, "agy-real", "99", "/var/lib/fleet/workspace", "/var/lib/fleet/.local/bin/agy-real")
	empty := ""
	rep, _ := Run(context.Background(), Options{Host: "node-2", RegistryDir: reg, ProcRoot: fp.root, TmuxPanes: &empty, NoCodex: true})
	if len(rep.Errors) != 0 {
		t.Fatalf("errors: %v", rep.Errors)
	}
	if len(rep.Sessions) != 1 || rep.Sessions[0].Tool != ToolAgy || rep.Sessions[0].Inbox != InboxNone {
		t.Fatalf("sessions=%+v", rep.Sessions)
	}
}

func TestAgyDiscoversInboundHTTP(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(501, 1, "agy-real", "22", "/var/lib/fleet/workspace", "/var/lib/fleet/.local/bin/agy-real")
	fdDir := filepath.Join(fp.root, strconv.Itoa(501), "fd")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cid := "00000000-0000-1000-a000-000000009010"
	lockTarget := filepath.Join(t.TempDir(), "presence", cid+".lock")
	if err := os.Symlink(lockTarget, filepath.Join(fdDir, "19")); err != nil {
		t.Fatal(err)
	}

	tempHome := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", origHome)

	sessionsDir := filepath.Join(tempHome, ".gemini", "antigravity-cli", "runtime", "sessions")
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now()

	t.Run("positive control", func(t *testing.T) {
		endpointFile := filepath.Join(sessionsDir, cid+".json")
		if err := os.WriteFile(endpointFile, []byte(`{"conversation_id": "00000000-0000-1000-a000-000000009010", "ls_address": "127.0.0.1:8080", "pid": 501}`), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(endpointFile)

		live, _, err := Agy(AgyOptions{Proc: Proc{Root: fp.root}, Host: "studio-host-2"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(live) != 1 {
			t.Fatalf("expected 1, got %d", len(live))
		}
		got := live[0]
		if got.Inbound != InboundHTTP {
			t.Errorf("expected InboundHTTP, got %v", got.Inbound)
		}
		if got.InboundTarget != "http://127.0.0.1:8080" {
			t.Errorf("expected http://127.0.0.1:8080, got %s", got.InboundTarget)
		}
	})

	t.Run("negative control bad host", func(t *testing.T) {
		endpointFile := filepath.Join(sessionsDir, cid+".json")
		if err := os.WriteFile(endpointFile, []byte(`{"conversation_id": "00000000-0000-1000-a000-000000009010", "ls_address": "198.51.100.2:8080", "pid": 501}`), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(endpointFile)

		live, _, err := Agy(AgyOptions{Proc: Proc{Root: fp.root}, Host: "studio-host-2"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(live) != 1 {
			t.Fatalf("expected 1, got %d", len(live))
		}
		if live[0].Inbound != InboundUnknown {
			t.Errorf("expected InboundUnknown, got %v", live[0].Inbound)
		}
	})

	t.Run("negative control bad pid", func(t *testing.T) {
		endpointFile := filepath.Join(sessionsDir, cid+".json")
		if err := os.WriteFile(endpointFile, []byte(`{"conversation_id": "00000000-0000-1000-a000-000000009010", "ls_address": "127.0.0.1:8080", "pid": 999}`), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(endpointFile)

		live, _, err := Agy(AgyOptions{Proc: Proc{Root: fp.root}, Host: "studio-host-2"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(live) != 1 {
			t.Fatalf("expected 1, got %d", len(live))
		}
		if live[0].Inbound != InboundUnknown {
			t.Errorf("expected InboundUnknown, got %v", live[0].Inbound)
		}
	})

	t.Run("negative control malformed", func(t *testing.T) {
		endpointFile := filepath.Join(sessionsDir, cid+".json")
		if err := os.WriteFile(endpointFile, []byte(`{"conversation_id": "00000000-0000-1000-a000-000000009010", "ls_address": "127.0.0.1:invalid", "pid": 501}`), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(endpointFile)

		live, _, err := Agy(AgyOptions{Proc: Proc{Root: fp.root}, Host: "studio-host-2"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(live) != 1 {
			t.Fatalf("expected 1, got %d", len(live))
		}
		if live[0].Inbound != InboundUnknown {
			t.Errorf("expected InboundUnknown, got %v", live[0].Inbound)
		}
	})
}

func TestAgyResilientRuntimeSessionFallbackAndNegativeControls(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(801, 1, "agy-real", "445566", "/var/lib/fleet/workspace", "/var/lib/fleet/.local/bin/agy-real")
	bootDir := filepath.Join(fp.root, "sys", "kernel", "random")
	if err := os.MkdirAll(bootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const liveBoot = "00000000-0000-3000-4000-000000009009"
	if err := os.WriteFile(filepath.Join(bootDir, "boot_id"), []byte(liveBoot+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	sessionsDir := filepath.Join(tempHome, ".gemini", "antigravity-cli", "runtime", "sessions")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cid := "00000000-0000-1000-a000-000000009010"
	epFile := filepath.Join(sessionsDir, cid+".json")
	writeEP := func(path, content string, mode os.FileMode) {
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}

	writeEP(epFile, `{"conversation_id":"`+cid+`","ls_address":"127.0.0.1:18080","pid":801,"proc_start":"445566","boot_id":"`+liveBoot+`","csrf_token":"secret-never-exposed"}`, 0o600)
	now := time.Date(2026, 11, 19, 6, 0, 0, 0, time.UTC)
	live, _, err := Agy(AgyOptions{Proc: Proc{Root: fp.root}, Host: "studio-host-2"}, now)
	if err != nil || len(live) != 1 {
		t.Fatalf("expected 1 live session without presence lock, got %d err=%v", len(live), err)
	}
	if live[0].ThreadID != cid || live[0].IdentitySource != "native_runtime_session" || live[0].Inbound != InboundHTTP || live[0].InboundTarget != "http://127.0.0.1:18080" {
		t.Fatalf("unexpected row: %+v", live[0])
	}

	writeEP(epFile, `{"conversation_id":"`+cid+`","ls_address":"127.0.0.1:18080","pid":801,"proc_start":"445566","boot_id":"wrong-boot-id"}`, 0o600)
	if _, _, verr := VerifyAgyRuntimeSession(Proc{Root: fp.root}, 801, os.Getuid(), cid); verr == nil {
		t.Fatal("expected wrong boot_id to be rejected")
	}

	writeEP(epFile, `{"conversation_id":"`+cid+`","ls_address":"127.0.0.1:18080","pid":801,"proc_start":"999999","boot_id":"`+liveBoot+`"}`, 0o600)
	if _, _, verr := VerifyAgyRuntimeSession(Proc{Root: fp.root}, 801, os.Getuid(), cid); verr == nil {
		t.Fatal("expected wrong proc_start to be rejected")
	}

	writeEP(epFile, `{"conversation_id":"`+cid+`","ls_address":"127.0.0.1:18080","pid":9999,"proc_start":"445566","boot_id":"`+liveBoot+`"}`, 0o600)
	if _, _, verr := VerifyAgyRuntimeSession(Proc{Root: fp.root}, 9999, os.Getuid(), cid); verr == nil {
		t.Fatal("expected dead PID to be rejected")
	}

	writeEP(epFile, `{"conversation_id":"`+cid+`","ls_address":"127.0.0.1:18080","pid":801,"proc_start":"445566","boot_id":"`+liveBoot+`"}`, 0o666)
	if _, _, verr := VerifyAgyRuntimeSession(Proc{Root: fp.root}, 801, os.Getuid(), cid); verr == nil {
		t.Fatal("expected world-writable 0666 session file to be rejected")
	}

	_ = os.Remove(epFile)
	targetFile := filepath.Join(t.TempDir(), "target.json")
	writeEP(targetFile, `{"conversation_id":"`+cid+`","ls_address":"127.0.0.1:18080","pid":801}`, 0o600)
	if err := os.Symlink(targetFile, epFile); err != nil {
		t.Fatal(err)
	}
	if _, _, verr := VerifyAgyRuntimeSession(Proc{Root: fp.root}, 801, os.Getuid(), cid); verr == nil {
		t.Fatal("expected symlink session file to be rejected")
	}
	_ = os.Remove(epFile)

	for _, banned := range []string{
		"blocked-cid-0001-1111-4000-8000-000000000001",
		"blocked-cid-0002-1111-4000-8000-000000000001",
		"blocked-cid-0003-1111-4000-8000-000000000001",
		"blocked-cid-0004-1111-4000-8000-000000000001",
	} {
		if !IsHazard5CID(banned) || !IsHazard5CID(banned+":worker-1") {
			t.Fatalf("expected banned-CID detection for %s", banned)
		}
		writeEP(filepath.Join(sessionsDir, banned+".json"), `{"conversation_id":"`+banned+`","ls_address":"127.0.0.1:18080","pid":801,"proc_start":"445566","boot_id":"`+liveBoot+`"}`, 0o600)
		if _, _, verr := VerifyAgyRuntimeSession(Proc{Root: fp.root}, 801, os.Getuid(), banned); verr == nil {
			t.Fatalf("expected banned-CID CID %s to be rejected", banned)
		}
	}
}

func TestAgySwarmWorkersIndexedFromMembersAndRemoteBoard(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(901, 1, "agy-real", "777", "/var/lib/fleet/workspace", "/var/lib/fleet/.local/bin/agy-real")
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	swarmCID := "00000000-0000-4000-9000-000000009034"
	sessionsDir := filepath.Join(tempHome, ".gemini", "antigravity-cli", "runtime", "sessions")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, swarmCID+".json"), []byte(`{"conversation_id":"`+swarmCID+`","ls_address":"127.0.0.1:19090","pid":901,"proc_start":"777"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	swarmDir := filepath.Join(tempHome, ".gemini", "antigravity-cli", "brain", swarmCID, "swarm")
	if err := os.MkdirAll(swarmDir, 0o700); err != nil {
		t.Fatal(err)
	}
	membersJSON := `{
		"title": "Test Swarm",
		"members": {
			"coordinator": {"role": "coordinator", "killed": false},
			"author-fleetmesh": {"role": "worker", "killed": false},
			"verifier-1": {"role": "worker", "killed": false},
			"old-helper": {"role": "worker", "killed": true}
		}
	}`
	if err := os.WriteFile(filepath.Join(swarmDir, "members.json"), []byte(membersJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteBoardJSON := `{
		"coordinator_cid": "` + swarmCID + `",
		"members": [
			{"name": "remote-worker", "role": "worker", "killed": false},
			{"name": "old-helper", "role": "worker", "killed": false}
		]
	}`
	if err := os.WriteFile(filepath.Join(swarmDir, "remote_board.json"), []byte(remoteBoardJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	workers := AgySwarmWorkers(tempHome, swarmCID)
	if len(workers) != 3 || workers[0] != "author-fleetmesh" || workers[1] != "remote-worker" || workers[2] != "verifier-1" {
		t.Fatalf("unexpected workers: %+v", workers)
	}
	live, _, err := Agy(AgyOptions{Proc: Proc{Root: fp.root}, Host: "studio-host-2"}, time.Now().UTC())
	if err != nil || len(live) != 4 {
		t.Fatalf("expected coordinator + 3 virtual workers (4 rows), got %d err=%v", len(live), err)
	}
	if live[1].ThreadID != swarmCID+":author-fleetmesh" || live[1].ParentThreadID != swarmCID || live[1].TargetWorker != "author-fleetmesh" {
		t.Fatalf("unexpected virtual worker row: %+v", live[1])
	}
}
