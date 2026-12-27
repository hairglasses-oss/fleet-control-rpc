package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// sharedHealthFixture serves probe.JuiceFSHealthPath without touching the
// host. checked_at is the mesh's own clock plus skew, read at call time, so a
// test that sets m.Now later still gets a fresh file. missing serves ENOENT.
type sharedHealthFixture struct {
	mesh    *Mesh
	verdict string
	skew    time.Duration
	missing bool
	raw     string
}

func (f sharedHealthFixture) ReadFile(p string) ([]byte, error) {
	if p != probe.JuiceFSHealthPath {
		return nil, fs.ErrNotExist
	}
	if f.missing {
		return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	}
	if f.raw != "" {
		return []byte(f.raw), nil
	}
	now := time.Now
	if f.mesh != nil && f.mesh.Now != nil {
		now = f.mesh.Now
	}
	return json.Marshal(map[string]string{"verdict": f.verdict, "checked_at": now().Add(f.skew).UTC().Format(time.RFC3339)})
}

func (sharedHealthFixture) Glob(string) ([]string, error) { return nil, nil }

func (sharedHealthFixture) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, probe.ErrNoExec
}

// fleet_handoff copies into st.shared only on a fresh "OK". Every refusal
// shape copies nothing, sends no message, says fail-closed in its reason, and
// writes one handoff/refused_shared_health journal line.
func TestHandoffRefusesWithoutSharedHealth(t *testing.T) {
	posts := make(chan relay.Inbound, 4)
	m := newMesh(t, posts)
	if err := os.MkdirAll(m.HandoffDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 11, 8, 16, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return fixed }
	var lines []string
	m.Journal = func(l string) { lines = append(lines, l) }
	src := filepath.Join(t.TempDir(), "bundle")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		src    sharedHealthFixture
		detail string
	}{
		{"missing", sharedHealthFixture{mesh: m, missing: true}, "health file unreadable"},
		{"stale", sharedHealthFixture{mesh: m, verdict: "OK", skew: -4 * time.Minute}, "health stale"},
		{"future", sharedHealthFixture{mesh: m, verdict: "OK", skew: time.Second}, "in the future"},
		{"degraded", sharedHealthFixture{mesh: m, verdict: "DEGRADED"}, `verdict "DEGRADED"`},
		{"not-json", sharedHealthFixture{mesh: m, raw: "{"}, "not valid JSON"},
	}
	for _, c := range cases {
		m.SharedHealth = c.src
		out, err := m.Handoff(context.Background(), "node-2", "alpha", src, "")
		if err != nil {
			t.Fatalf("%s: err %v", c.name, err)
		}
		if out["verdict"] != "REFUSED" || !strings.Contains(out["health"].(string), c.detail) {
			t.Fatalf("%s: %v", c.name, out)
		}
		if r := out["reason"].(string); !strings.HasPrefix(r, "fail-closed, not an outage") || !strings.Contains(r, probe.JuiceFSHealthPath) {
			t.Fatalf("%s: reason %q", c.name, r)
		}
	}
	if ents, err := os.ReadDir(m.HandoffDir); err != nil || len(ents) != 0 {
		t.Fatalf("refused handoffs wrote into the handoff dir: %v %v", ents, err)
	}
	select {
	case in := <-posts:
		t.Fatalf("a refused handoff sent a message: %+v", in)
	default:
	}
	if len(lines) != len(cases) {
		t.Fatalf("journal lines = %d, want %d", len(lines), len(cases))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("journal line %q: %v", lines[0], err)
	}
	for k, want := range map[string]string{"event": "handoff", "verdict": "refused_shared_health", "from_host": "node-1", "from_session": "self-sid", "to_host": "node-2", "to_session": "alpha", "via": "mcp"} {
		if rec[k] != want {
			t.Errorf("journal %s = %v, want %q", k, rec[k], want)
		}
	}
	if r, _ := rec["reason"].(string); !strings.Contains(r, "health file unreadable") {
		t.Errorf("journal reason = %q", r)
	}

	// control: a fresh OK copies (the gate is not a constant refusal)
	m.SharedHealth = sharedHealthFixture{mesh: m, verdict: "OK"}
	out, err := m.Handoff(context.Background(), "node-2", "alpha", src, "")
	if err != nil || out["verdict"] != "COPIED" {
		t.Fatalf("fresh OK: %v %v", out, err)
	}
	if len(lines) != len(cases) {
		t.Fatalf("an allowed handoff wrote a refusal line: %q", lines[len(lines)-1])
	}
}

// With no SharedHealth set, the preflight reads the real host path; on a host
// without the file that is a refusal, never a pass.
func TestHandoffDefaultSourceIsLiveHost(t *testing.T) {
	if _, err := os.Stat(probe.JuiceFSHealthPath); !errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s present or unreadable on this host (%v); the default-source refusal is only asserted where it is absent", probe.JuiceFSHealthPath, err)
	}
	posts := make(chan relay.Inbound, 1)
	m := newMesh(t, posts)
	m.SharedHealth = nil
	out, err := m.Handoff(context.Background(), "node-2", "alpha", t.TempDir(), "")
	if err != nil || out["verdict"] != "REFUSED" {
		t.Fatalf("default source on a host without %s: %v %v", probe.JuiceFSHealthPath, out, err)
	}
}

func TestHandoffNeverFallsBackOnFailedGate(t *testing.T) {
	for _, verdict := range []string{"DEGRADED", "OK"} {
		t.Run(verdict, func(t *testing.T) {
			posts := make(chan relay.Inbound, 1)
			m := newMesh(t, posts)
			m.SharedHealth = sharedHealthFixture{mesh: m, verdict: verdict}
			called := false
			m.Rsync = func(context.Context, string, string, string) error { called = true; return nil }
			src := t.TempDir()
			out, err := m.Handoff(context.Background(), "node-2", "alpha", src, "")
			want := "REFUSED"
			if verdict == "OK" {
				want = "UNAVAILABLE"
			}
			if err != nil || out["verdict"] != want || called {
				t.Fatalf("gate=%s out=%v err=%v rsync=%v", verdict, out, err, called)
			}
			if _, err := os.Stat(m.HandoffDir); !os.IsNotExist(err) {
				t.Fatal("failed gate created handoff root")
			}
			select {
			case <-posts:
				t.Fatal("failed gate sent a message")
			default:
			}
		})
	}
}

func TestHandoffCollisionNeverModifiesExistingDestination(t *testing.T) {
	posts := make(chan relay.Inbound, 2)
	m := newMesh(t, posts)
	if err := os.MkdirAll(m.HandoffDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m.Now = func() time.Time { return time.Date(2026, 11, 8, 16, 0, 0, 0, time.UTC) }
	src := filepath.Join(t.TempDir(), "bundle")
	if err := os.WriteFile(src, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := m.Handoff(context.Background(), "node-2", "alpha", src, "")
	if err != nil || out["verdict"] != "COPIED" {
		t.Fatalf("control: %v %v", out, err)
	}
	<-posts
	if err := os.WriteFile(src, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Handoff(context.Background(), "node-2", "alpha", src, ""); err == nil {
		t.Fatal("collision accepted")
	}
	got, err := os.ReadFile(filepath.Join(out["dest"].(string), "bundle"))
	if err != nil || string(got) != "original" {
		t.Fatalf("existing destination modified: %q %v", got, err)
	}
	select {
	case <-posts:
		t.Fatal("collision sent a message")
	default:
	}
}
