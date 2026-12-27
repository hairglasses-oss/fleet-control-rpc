package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func sessFacts(kv ...string) map[string]string {
	f := map[string]string{"sessmem.state": "observed", "sessmem.basis": "pss"}
	for i := 0; i+1 < len(kv); i += 2 {
		f[kv[i]] = kv[i+1]
	}
	return f
}

func applySess(t *testing.T, s *Store, hid string, at time.Time, facts map[string]string) {
	t.Helper()
	rep := report(hid, model.TagAgentHost, 1, at)
	rep.Report.Facts = facts
	if err := s.ApplyHostReport(context.Background(), rep, at); err != nil {
		t.Fatal(err)
	}
}

func sessSamples(t *testing.T, s *Store, since time.Time) []model.SessMemSample {
	t.Helper()
	r, err := s.SessMemSamples(context.Background(), since)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSessMemThroughApplyHostReport(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-2")
	t0 := time.Date(2026, 11, 13, 17, 0, 0, 0, time.UTC)
	applySess(t, s, "node-2", t0, sessFacts("sessmem.claude.n", "3", "sessmem.claude.mib", "700,500,300", "sessmem.codex.n", "1", "sessmem.codex.mib", "1447"))
	got := sessSamples(t, s, time.Time{})
	if len(got) != 2 || got[0].Tool != "claude" || got[0].N != 3 || len(got[0].MiB) != 3 || got[0].MiB[0] != 700 || got[1].Tool != "codex" || got[0].Basis != "pss" || !got[0].At.Equal(t0) {
		t.Fatalf("samples = %+v", got)
	}
	// Inside sessMemEvery nothing new is stored; after it, a new sample is.
	applySess(t, s, "node-2", t0.Add(sessMemEvery-time.Second), sessFacts("sessmem.claude.n", "1", "sessmem.claude.mib", "9"))
	if n := len(sessSamples(t, s, time.Time{})); n != 2 {
		t.Fatalf("sampled inside the interval: %d rows", n)
	}
	applySess(t, s, "node-2", t0.Add(sessMemEvery), sessFacts())
	got = sessSamples(t, s, t0.Add(time.Second))
	if len(got) != 1 || got[0].Tool != "" || got[0].N != 0 {
		t.Fatalf("an empty reading should store one tool-less row: %+v", got)
	}
}

func TestSessMemValidation(t *testing.T) {
	t0 := time.Date(2026, 11, 13, 17, 0, 0, 0, time.UTC)
	cases := map[string]map[string]string{
		"not observed":  {"sessmem.state": "error", "sessmem.claude.n": "1", "sessmem.claude.mib": "5"},
		"bad basis":     {"sessmem.state": "observed", "sessmem.basis": "vss", "sessmem.claude.n": "1", "sessmem.claude.mib": "5"},
		"list > n":      sessFacts("sessmem.claude.n", "1", "sessmem.claude.mib", "5,4"),
		"list over cap": sessFacts("sessmem.claude.n", "100", "sessmem.claude.mib", strings.Repeat("1,", 64)+"1"),
		"negative":      sessFacts("sessmem.claude.n", "1", "sessmem.claude.mib", "-5"),
		"too big":       sessFacts("sessmem.claude.n", "1", "sessmem.claude.mib", "2000000"),
		"junk":          sessFacts("sessmem.claude.n", "1", "sessmem.claude.mib", "x"),
		"unknown tool":  sessFacts("sessmem.gemini.n", "1", "sessmem.gemini.mib", "5"),
		"zero n":        sessFacts("sessmem.claude.n", "0", "sessmem.claude.mib", ""),
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			ensure(t, s, "node-2")
			applySess(t, s, "node-2", t0, f)
			for _, r := range sessSamples(t, s, time.Time{}) {
				if r.Tool != "" {
					t.Fatalf("invalid reading stored: %+v", r)
				}
			}
		})
	}
}

func TestSessMemRetention(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-2")
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	applySess(t, s, "node-2", t0, sessFacts("sessmem.claude.n", "1", "sessmem.claude.mib", "5"))
	applySess(t, s, "node-2", t0.Add(sessMemRetention+time.Hour), sessFacts("sessmem.claude.n", "1", "sessmem.claude.mib", "6"))
	got := sessSamples(t, s, time.Time{})
	if len(got) != 1 || got[0].MiB[0] != 6 {
		t.Fatalf("old sample not pruned: %+v", got)
	}
}

func TestSessMemSamplesWithoutTable(t *testing.T) {
	s := newStore(t)
	if r, err := s.SessMemSamples(context.Background(), time.Time{}); err != nil || r != nil {
		t.Fatalf("got %v %v", r, err)
	}
}
