package api

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// No tick, drain or quota path stops a placement: outside the handler file,
// nothing in the repo calls the ladder, and runStop is started only by the POST
// handler, by priority preemption (preempt.go), whose only entry
// (maybePreempt) is called from the queue pass under `if s.Preempt` (default
// off, FCP_PREEMPT=1), and by session-deadline enforcement (deadline.go),
// whose pass runs only from SessionDeadlineTick under `if !s.SessionDeadline`
// (default off, FCP_SESSION_DEADLINE=1) and is capped per pass. This reads the sources, so a new automatic caller turns
// it red and has to be argued for.
func TestNoAutomaticStopCaller(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	allowed := map[string]int{
		// file (slash form, from the repo root) -> calls of .StopLadder( it may hold
		"internal/controller/api/stop.go": 1,
	}
	allowedRunStop := map[string]int{
		// file -> s.runStop( starts it may hold
		"internal/controller/api/stop.go":    1,
		"internal/controller/api/preempt.go": 1,
		// session-deadline enforcement: deadlinePass, reached only through
		// SessionDeadlineTick under `if !s.SessionDeadline` (default off,
		// FCP_SESSION_DEADLINE=1), capped per pass; checked below.
		"internal/controller/api/deadline.go": 1,
	}
	calls := map[string]int{}
	runStopsIn := map[string]int{}
	runStops := 0
	preemptCalls := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "vendor") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		prev := ""
		for _, ln := range strings.Split(string(b), "\n") {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "//") || strings.HasPrefix(ln, "func ") || strings.HasPrefix(ln, "StopLadder(") {
				continue // comments, definitions, the interface method
			}
			if strings.Contains(ln, ".StopLadder(") {
				calls[rel]++
			}
			if strings.Contains(ln, "s.runStop(") {
				runStops++
				runStopsIn[rel]++
				if allowedRunStop[rel] == 0 {
					t.Errorf("%s starts a stop ladder", rel)
				}
			}
			if strings.Contains(ln, "s.maybePreempt(") {
				preemptCalls++
				// The call sits in the queue pass, directly under the flag check
				// (the line before it is `before := budget` inside `if s.Preempt`).
				if rel != "internal/controller/api/queue.go" {
					t.Errorf("%s calls maybePreempt; only the queue pass may", rel)
				}
			}
			if strings.Contains(ln, "maybePreempt") && rel == "internal/controller/api/queue.go" && !strings.Contains(prev, "before := budget") {
				t.Errorf("queue.go: maybePreempt call is not directly under the `if s.Preempt` block (previous line %q)", prev)
			}
			if ln != "" {
				prev = ln
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for f, n := range calls {
		if allowed[f] != n {
			t.Errorf("%s calls .StopLadder( %d times, allowed %d", f, n, allowed[f])
		}
	}
	for f, n := range runStopsIn {
		if allowedRunStop[f] != n {
			t.Errorf("%s starts runStop %d times, allowed %d", f, n, allowedRunStop[f])
		}
	}
	if calls["internal/controller/api/stop.go"] != 1 || runStops != 3 {
		t.Errorf("StopLadder calls in the handler file %d, runStop starts %d, want 1 and 3 (handler + preempt + session deadline)", calls["internal/controller/api/stop.go"], runStops)
	}
	if preemptCalls != 1 {
		t.Errorf("maybePreempt is called %d times, want exactly 1 (the queue pass, under s.Preempt)", preemptCalls)
	}
	// The deadline pass is reached only from SessionDeadlineTick, whose
	// first statement returns unless the flag is on, and the tick hook is
	// called only by the controller's ticker; the pass honours its cap.
	d, err := os.ReadFile(filepath.Join(root, "internal", "controller", "api", "deadline.go"))
	if err != nil {
		t.Fatal(err)
	}
	ds := string(d)
	if !strings.Contains(ds, "func (s *Server) SessionDeadlineTick(ctx context.Context) {\n\tif !s.SessionDeadline || !s.deadlineRunning.CompareAndSwap(false, true) {\n\t\treturn\n\t}") {
		t.Error("deadline.go: SessionDeadlineTick does not return first unless s.SessionDeadline")
	}
	if n := strings.Count(ds, "s.deadlinePass(ctx)"); n != 1 {
		t.Errorf("deadline.go: deadlinePass called %d times, want 1 (inside SessionDeadlineTick)", n)
	}
	if !strings.Contains(ds, "if budget <= 0 {\n\t\t\tcapped++\n\t\t\tcontinue\n\t\t}") {
		t.Error("deadline.go: the per-pass cap check is gone")
	}
	tickCallers := 0
	_ = filepath.WalkDir(root, func(path string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(path)
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		for _, ln := range strings.Split(string(b), "\n") {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "//") || strings.HasPrefix(ln, "func ") {
				continue
			}
			if strings.Contains(ln, ".deadlinePass(") && rel != "internal/controller/api/deadline.go" {
				t.Errorf("%s calls deadlinePass", rel)
			}
			if strings.Contains(ln, ".SessionDeadlineTick(") {
				tickCallers++
				if rel != "cmd/fleet-controller/main.go" {
					t.Errorf("%s calls SessionDeadlineTick; only the controller ticker may", rel)
				}
			}
		}
		return nil
	})
	if tickCallers != 1 {
		t.Errorf("SessionDeadlineTick is called %d times, want 1 (the controller ticker)", tickCallers)
	}
	// The flag check itself must guard the call.
	q, err := os.ReadFile(filepath.Join(root, "internal", "controller", "api", "queue.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(q), "if s.Preempt && tried && !launched {\n\t\t\tbefore := budget\n\t\t\ts.maybePreempt(") {
		t.Error("queue.go: the maybePreempt call is not guarded by `if s.Preempt && tried && !launched`")
	}
}
