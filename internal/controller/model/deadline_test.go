package model

import (
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

func TestSessionDeadline(t *testing.T) {
	start := time.Date(2026, 11, 13, 20, 0, 0, 0, time.UTC)
	p := Placement{Kind: agent.KindAgent, State: PlRunning}
	if _, ok := p.SessionDeadline(); ok {
		t.Fatal("unstarted placement has a deadline")
	}
	p.StartedAt = &start
	if at, ok := p.SessionDeadline(); !ok || !at.Equal(start.Add(12*time.Hour)) {
		t.Fatalf("default %s %v", at, ok)
	}
	if p.PastDeadline(start.Add(12*time.Hour-time.Second)) || !p.PastDeadline(start.Add(12*time.Hour)) {
		t.Fatal("past boundary")
	}
	renewed := start.Add(20 * time.Hour)
	p.DeadlineAt = &renewed
	if at, _ := p.SessionDeadline(); !at.Equal(renewed) || p.PastDeadline(start.Add(13*time.Hour)) {
		t.Fatalf("renewed %s", at)
	}
	// Ceiling: from the launch argv, else the 12h30m backstop.
	if c := p.ScopeCeiling(); !c.Equal(start.Add(agent.ScopeRuntimeMax)) {
		t.Fatalf("fallback ceiling %s", c)
	}
	p.Launch = &agent.LaunchResult{Argv: []string{"systemd-run", "-p", "RuntimeMaxSec=259200", "--"}}
	if c := p.ScopeCeiling(); !c.Equal(start.Add(72 * time.Hour)) {
		t.Fatalf("argv ceiling %s", c)
	}
	p.Launch.Argv = []string{"RuntimeMaxSec=garbage"}
	if c := p.ScopeCeiling(); !c.Equal(start.Add(agent.ScopeRuntimeMax)) {
		t.Fatalf("bad argv ceiling %s", c)
	}
	// A job never has one; nor does anything but RUNNING count as past.
	j := Placement{Kind: agent.KindJob, State: PlRunning, StartedAt: &start}
	if j.Deadline(start.Add(24*time.Hour), true) != nil || j.PastDeadline(start.Add(24*time.Hour)) {
		t.Fatal("job deadline")
	}
	p.State = PlStartUnknown
	if p.PastDeadline(start.Add(30 * time.Hour)) {
		t.Fatal("START_UNKNOWN counted")
	}
}
