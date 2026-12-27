package model

import (
	"math"
	"testing"
	"time"
)

func TestDecayedSeatHours(t *testing.T) {
	now := time.Date(2026, 11, 13, 14, 0, 0, 0, time.UTC)
	at := func(h float64) time.Time { return now.Add(-time.Duration(h * float64(time.Hour))) }
	end := func(h float64) *time.Time { e := at(h); return &e }
	runs := []HolderRun{
		{Holder: "a", Start: at(1), End: end(0)},   // 1 h ending now
		{Holder: "b", Start: at(25), End: end(24)}, // the same hour, a day ago
		{Holder: "c", Start: at(1)},                // running for 1 h
		{Holder: "d", Start: at(-1)},               // starts in the future
		{Holder: "e", Start: at(1), End: end(2)},   // ends before it starts
		{Holder: "f", Start: at(1), End: end(-5)},  // end after now is clamped to now
		{Holder: "a", Start: at(49), End: end(48)}, // a second run, two days ago
	}
	got := DecayedSeatHours(runs, now)
	k := 24 / math.Ln2
	oneHour := k * (1 - math.Pow(0.5, 1.0/24))
	want := map[string]float64{
		"a": oneHour + oneHour/4,
		"b": oneHour / 2,
		"c": oneHour,
		"f": oneHour,
	}
	if len(got) != len(want) {
		t.Fatalf("holders %v, want %v", got, want)
	}
	for h, w := range want {
		if math.Abs(got[h]-w) > 1e-9 {
			t.Errorf("%s: %.12f want %.12f", h, got[h], w)
		}
	}
	if oneHour < 0.98 || oneHour > 1 {
		t.Errorf("one recent hour weighs %.4f", oneHour)
	}
}

func TestFairShareScore(t *testing.T) {
	if got := FairShareScore(3, 2*time.Hour); got != 1 {
		t.Errorf("3 - 2: %v", got)
	}
	if got := FairShareScore(10, 20*time.Hour); got != 10-FairShareAgeBonusCap {
		t.Errorf("capped: %v", got)
	}
	if got := FairShareScore(1, -time.Hour); got != 1 {
		t.Errorf("negative wait: %v", got)
	}
}
