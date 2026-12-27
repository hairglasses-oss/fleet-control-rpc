package discover

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeBindingRequiresLiveStartAndConsent(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(501, 1, "codex-real", "123", "/work", "codex-real")
	now := time.Now().UTC()
	id := "00000000-0000-7000-a000-000000009001"
	b := ProviderBindings{Schema: "fleet.provider-bindings.v1", Host: "node-1", ObservedAt: now, Source: "native-session-owner", Bindings: []ProviderBinding{{Provider: ToolCodex, ThreadID: id, PID: 501, ProcStart: "123", MailboxConsent: true}}}
	path := filepath.Join(t.TempDir(), "bindings.json")
	save := func() {
		raw, _ := json.Marshal(b)
		if e := os.WriteFile(path, raw, 0o600); e != nil {
			t.Fatal(e)
		}
	}
	save()
	l, e := BindNativeOwners(path, "node-1", Proc{Root: fp.root}, now, nil)
	if e != nil || len(l) != 1 || l[0].SessionID != id || !l[0].MailboxEnabled {
		t.Fatal(l, e)
	}
	b.Bindings[0].ProcStart = "old"
	save()
	l, e = BindNativeOwners(path, "node-1", Proc{Root: fp.root}, now, nil)
	if e != nil || len(l) != 0 {
		t.Fatal("stale process accepted", l, e)
	}
	b.ObservedAt = now.Add(-16 * time.Minute)
	save()
	if _, e = BindNativeOwners(path, "node-1", Proc{Root: fp.root}, now, nil); e == nil {
		t.Fatal("stale owner receipt accepted")
	}
}

func TestCodexRealAndExactResumeIdentity(t *testing.T) {
	fp := newFakeProc(t)
	id := "00000000-0000-7000-a000-000000009001"
	fp.add(501, 1, "codex-real", "123", "/work", "/bin/codex-real", "resume", id)
	l, _, e := Codex(CodexOptions{Proc: Proc{Root: fp.root}, Host: "node-1"}, time.Now())
	if e != nil || len(l) != 1 || l[0].ThreadID != id || l[0].SessionID != id || l[0].ProcessID == id || l[0].MailboxEnabled {
		t.Fatal(l, e)
	}
	for _, argv := range [][]string{{"codex", "--", "resume", id}, {"codex", "prompt", "resume", id}, {"codex", "-c", "resume", id}, {"codex", "resume", "--last"}} {
		if resumeThread(argv) != "" {
			t.Fatal("inferred UUID", argv)
		}
	}
}

func TestSharedNativeDaemonKeepsDistinctLogicalThreads(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(501, 1, "codex", "123", "/work", "codex", "app-server")
	now := time.Now().UTC()
	b := ProviderBindings{Schema: "fleet.provider-bindings.v1", Host: "node-1", Source: "native-session-owner", ObservedAt: now}
	for _, id := range []string{"00000000-0000-7000-a000-000000009001", "00000000-0000-7000-a000-000000009002"} {
		b.Bindings = append(b.Bindings, ProviderBinding{Provider: ToolCodex, ThreadID: id, PID: 501, ProcStart: "123", MailboxConsent: true})
	}
	raw, _ := json.Marshal(b)
	path := filepath.Join(t.TempDir(), "bindings.json")
	os.WriteFile(path, raw, 0o600)
	l, e := BindNativeOwners(path, "node-1", Proc{Root: fp.root}, now, nil)
	if e != nil || len(l) != 2 || l[0].ThreadID == l[1].ThreadID {
		t.Fatal(l, e)
	}
}

func TestNativeOwnerExpiryNotExtendedToMeshTTL(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(501, 1, "codex", "123", "/work", "codex")
	now := time.Now().UTC()
	b := ProviderBindings{Schema: "fleet.provider-bindings.v1", Host: "node-1", Source: "native-session-owner", ObservedAt: now.Add(-6 * time.Minute), ExpiresAt: now.Add(-time.Minute), Bindings: []ProviderBinding{{Provider: ToolCodex, ThreadID: "00000000-0000-4000-8000-000000000001", PID: 501, ProcStart: "123", MailboxConsent: true}}}
	raw, _ := json.Marshal(b)
	path := filepath.Join(t.TempDir(), "bindings.json")
	os.WriteFile(path, raw, 0o600)
	if _, e := BindNativeOwners(path, "node-1", Proc{Root: fp.root}, now, nil); e == nil {
		t.Fatal("expired native proof extended to15minutes")
	}
}

func TestEmptyProviderBindingsPlaceholderDoesNotPoisonScan(t *testing.T) {
	fp := newFakeProc(t)
	now := time.Now().UTC()
	b := ProviderBindings{Schema: "fleet.provider-bindings.v1", Host: "studio-host-2", Source: "native-session-owner", ObservedAt: now.Add(-15 * time.Hour), Bindings: []ProviderBinding{}}
	raw, _ := json.Marshal(b)
	path := filepath.Join(t.TempDir(), "bindings.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	base := []Local{{Session: Session{SessionID: "agy:studio-host-2:00000000-0000-4000-b000-000000009028", Tool: ToolAgy, PID: 501}}}
	l, err := BindNativeOwners(path, "studio-host-2", Proc{Root: fp.root}, now, base)
	if err != nil || len(l) != 1 {
		t.Fatalf("empty placeholder poisoned scan: l=%+v err=%v", l, err)
	}
	if _, err := BindNativeOwners(path, "studio-host", Proc{Root: fp.root}, now, base); err == nil {
		t.Fatal("wrong host accepted for empty bindings")
	}
}
