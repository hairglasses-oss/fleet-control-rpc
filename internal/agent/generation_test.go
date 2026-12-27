package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHeartbeatGeneration: every heartbeat carries the same generation for the
// life of the process (boot id read once, AgentStart fixed at the first
// heartbeat, not re-read on later ticks); a missing or malformed boot id file
// yields an empty boot id, never a failed heartbeat; and a new Agent (a
// restart) gets a new AgentStart.
func TestHeartbeatGeneration(t *testing.T) {
	const boot = "00000000-0000-4000-9000-000000009015"
	dir := t.TempDir()
	path := filepath.Join(dir, "boot_id")
	if err := os.WriteFile(path, []byte(boot+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := fixedNow
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	a.BootIDPath = path
	a.Now = func() time.Time { return clock }

	hb1, _ := a.TickHeartbeat(context.Background())
	if hb1.Generation == nil || hb1.Generation.BootID != boot || !hb1.Generation.AgentStart.Equal(fixedNow) {
		t.Fatalf("first generation %+v", hb1.Generation)
	}
	// Later tick: the clock moved and the file changed; the generation must not.
	clock = fixedNow.Add(time.Minute)
	if err := os.WriteFile(path, []byte("7c9d0e1f-2a3b-4c5d-8e6f-0123456789ab\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hb2, _ := a.TickHeartbeat(context.Background())
	if hb2.Generation == nil || *hb2.Generation != *hb1.Generation {
		t.Fatalf("generation moved within one process: %+v then %+v", hb1.Generation, hb2.Generation)
	}
	raw, err := json.Marshal(hb2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"generation":{"boot_id":"`+boot+`","agent_start":"`) {
		t.Errorf("wire form %s", raw)
	}

	// A restart: a fresh Agent gets a new start.
	b := newAgent(t, emptyUnitsRunner(), sampleReport())
	b.BootIDPath = path
	b.Now = func() time.Time { return clock }
	hb3, _ := b.TickHeartbeat(context.Background())
	if hb3.Generation == nil || hb3.Generation.AgentStart.Equal(hb1.Generation.AgentStart) {
		t.Fatalf("restart kept the old start: %+v", hb3.Generation)
	}

	for name, content := range map[string]*string{"missing": nil, "garbage": ptr("NOT A BOOT ID\n"), "empty": ptr("")} {
		c := newAgent(t, emptyUnitsRunner(), sampleReport())
		c.BootIDPath = filepath.Join(t.TempDir(), "boot_id")
		if content != nil {
			if err := os.WriteFile(c.BootIDPath, []byte(*content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		hb, _ := c.TickHeartbeat(context.Background())
		if hb.Generation == nil || hb.Generation.BootID != "" || hb.Generation.AgentStart.IsZero() {
			t.Errorf("%s boot id file: generation %+v, want empty boot id and a start", name, hb.Generation)
		}
	}
}

func TestValidBootID(t *testing.T) {
	for s, want := range map[string]bool{
		"00000000-0000-4000-9000-000000009015": true,
		"abc":                                  true,
		"":                                     false,
		"ABC":                                  false,
		"1b6f 3c2e":                            false,
		strings.Repeat("a", 64):                true,
		strings.Repeat("a", 65):                false,
	} {
		if got := ValidBootID(s); got != want {
			t.Errorf("ValidBootID(%q) = %v, want %v", s, got, want)
		}
	}
}
