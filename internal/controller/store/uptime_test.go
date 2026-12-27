package store

import (
	"context"
	"testing"
	"time"
)

func TestUptimes(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	base := t0 // minute-aligned
	at := func(min int, sec int) time.Time {
		return base.Add(time.Duration(min)*time.Minute + time.Duration(sec)*time.Second)
	}
	// An ancient minute for "a": pruned by the next record (older than UptimeKeep).
	if err := s.RecordUptime(ctx, "a", base.Add(-UptimeKeep-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for m := 0; m < 120; m++ {
		if m >= 50 && m < 60 {
			continue // ten missed minutes
		}
		for _, sec := range []int{0, 30} { // two heartbeats a minute: one row
			if err := s.RecordUptime(ctx, "a", at(m, sec)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, rec := range []struct {
		hid string
		min int
	}{{"b", 119}, {"c", 120}} {
		if err := s.RecordUptime(ctx, rec.hid, at(rec.min, 5)); err != nil {
			t.Fatal(err)
		}
	}
	var rows int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM fleet_host_uptime WHERE hid='a'`).Scan(&rows); err != nil || rows != 110 {
		t.Fatalf("a rows %d (%v), want 110: duplicate minute or no prune", rows, err)
	}
	now := at(120, 30) // minute 120 is in progress: excluded
	day, err := s.Uptimes(ctx, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	a := day["a"]
	if a.ExpectedMinutes != 120 || a.HeardMinutes != 110 || a.Ratio != 110.0/120 || a.WindowS != 86400 || a.CoveredS != 7200 {
		t.Fatalf("a %+v", a)
	}
	if b := day["b"]; b.ExpectedMinutes != 1 || b.Ratio != 1 {
		t.Fatalf("b %+v", b)
	}
	if c, ok := day["c"]; ok {
		t.Fatalf("c has no completed minute yet but reads %+v", c)
	}
	hour, err := s.Uptimes(ctx, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if a := hour["a"]; a.ExpectedMinutes != 60 || a.HeardMinutes != 60 || a.Ratio != 1 {
		t.Fatalf("1h window a %+v (missed minutes 50-59 are outside it)", a)
	}
}
