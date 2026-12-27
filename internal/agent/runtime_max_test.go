package agent

import (
	"slices"
	"strings"
	"testing"
)

// TestRuntimeMaxS: a job's declared ceiling becomes the scope's
// RuntimeMaxSec; Validate refuses it out of range; an agent may carry
// one up to AgentRuntimeCeiling.
func TestRuntimeMaxS(t *testing.T) {
	job := goodSpec()
	job.Kind = KindJob
	job.RuntimeMaxS = 900
	if msg := Validate(job); msg != "" {
		t.Fatalf("valid job refused: %s", msg)
	}
	argv := launchArgv(job)
	if !slices.Contains(argv, "RuntimeMaxSec=900") || slices.Contains(argv, "RuntimeMaxSec=45000") {
		t.Fatalf("argv: %q", argv)
	}
	job.RuntimeMaxS = 0
	if !slices.Contains(launchArgv(job), "RuntimeMaxSec=45000") {
		t.Fatal("0 must keep the backstop")
	}
	for _, tc := range []struct {
		kind string
		n    int
		want string
	}{
		{KindAgent, 59, "60..259200 for kind agent"},
		{KindAgent, 259201, "60..259200 for kind agent"},
		{KindJob, 59, "60..45000"},
		{KindJob, 45001, "60..45000"},
		{KindJob, -1, "60..45000"},
	} {
		s := goodSpec()
		s.Kind, s.RuntimeMaxS = tc.kind, tc.n
		if msg := Validate(s); !strings.Contains(msg, tc.want) {
			t.Errorf("%s %d: %q, want %q", tc.kind, tc.n, msg, tc.want)
		}
	}
	// An agent may carry runtime_max_s up to AgentRuntimeCeiling (72 h),
	// sent only by a controller enforcing session deadlines.
	for _, n := range []int{60, 900, 259200} {
		s := goodSpec()
		s.Kind, s.RuntimeMaxS = KindAgent, n
		if msg := Validate(s); msg != "" {
			t.Errorf("agent bound %d refused: %s", n, msg)
		}
	}
	ag := goodSpec()
	ag.Kind, ag.RuntimeMaxS = KindAgent, 259200
	if !slices.Contains(launchArgv(ag), "RuntimeMaxSec=259200") {
		t.Fatalf("agent argv: %q", launchArgv(ag))
	}
	for _, n := range []int{60, 45000} {
		s := goodSpec()
		s.Kind, s.RuntimeMaxS = KindJob, n
		if msg := Validate(s); msg != "" {
			t.Errorf("bound %d refused: %s", n, msg)
		}
	}
}
