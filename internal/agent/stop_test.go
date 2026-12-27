package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const ladderCG = "/user.slice/user-1000.slice/user@1000.service/agent.slice/agent-agent_p_0001.slice"

// ladderRig is a Ladder over a temp cgroup tree and a scripted runner.
type ladderRig struct {
	t      *testing.T
	root   string
	dir    string
	mu     sync.Mutex
	clock  time.Time
	calls  []string
	active string // ActiveState the fake systemctl reports
	cg     string // ControlGroup the fake systemctl reports
	errs   map[string]error
	// onSleep runs after every poll sleep with the number of sleeps so far.
	onSleep func(n int)
	// onKill runs when the SIGTERM is sent.
	onKill func()
	sleeps int
	// panes are the pane pids tmux lists; nil means the tmux server is gone
	// (list-panes fails). paneCG is the cgroup each listed pid reads.
	panes  []int
	paneCG string
}

func newLadderRig(t *testing.T) *ladderRig {
	t.Helper()
	r := &ladderRig{t: t, root: t.TempDir(), clock: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC), active: "active", cg: ladderCG, errs: map[string]error{}}
	r.dir = filepath.Join(r.root, ladderCG)
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.events("1")
	if err := os.WriteFile(filepath.Join(r.dir, "cgroup.kill"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *ladderRig) events(v string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, "cgroup.events"), []byte("populated "+v+"\nfrozen 0\n"), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *ladderRig) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, key)
	if e, ok := r.errs[key]; ok {
		return nil, e
	}
	switch key {
	case "systemctl --user show -p ActiveState --value agent-agent_p_0001.slice":
		return []byte(r.active + "\n"), nil
	case "systemctl --user show -p ControlGroup --value agent-agent_p_0001.slice":
		return []byte(r.cg + "\n"), nil
	case "systemctl --user kill --kill-whom=all --signal=SIGTERM agent-agent_p_0001.slice":
		if r.onKill != nil {
			r.onKill()
		}
		return nil, nil
	case "systemctl --user stop agent-agent_p_0001.slice":
		return nil, nil
	case "tmux -L agent-p-0001 list-panes -a -F #{pane_pid}":
		if r.panes == nil {
			return nil, errors.New("no server running")
		}
		var b strings.Builder
		for _, p := range r.panes {
			b.WriteString(strconv.Itoa(p) + "\n")
		}
		return []byte(b.String()), nil
	}
	if strings.HasPrefix(key, "cat /proc/") && strings.HasSuffix(key, "/cgroup") {
		return []byte("0::" + r.paneCG + "\n"), nil
	}
	r.t.Errorf("unexpected command %q", key)
	return nil, errors.New("unexpected")
}

func (r *ladderRig) ladder() Ladder {
	return Ladder{
		Runner: r, Root: r.root,
		Now: func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.clock },
		Sleep: func(_ context.Context, d time.Duration) error {
			r.mu.Lock()
			r.clock = r.clock.Add(d)
			r.sleeps++
			n, f := r.sleeps, r.onSleep
			r.mu.Unlock()
			if f != nil {
				f(n)
			}
			return nil
		},
	}
}

func (r *ladderRig) called(substr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func stepNames(res StopResult) []string {
	var out []string
	for _, s := range res.Steps {
		out = append(out, s.Step)
	}
	return out
}

func eq(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

func ladderSpec() LaunchSpec { return LaunchSpec{Kind: KindAgent, PlacementID: "p-0001"} }

func killed(r *ladderRig) bool {
	b, err := os.ReadFile(filepath.Join(r.dir, "cgroup.kill"))
	return err == nil && string(b) == "1"
}

// The process exits inside the grace: SIGNALED, GRACE, CONFIRMED, and no KILLED
// step; cgroup.kill is never written.
func TestLadderExitsWithinGrace(t *testing.T) {
	r := newLadderRig(t)
	r.onSleep = func(n int) {
		if n == 3 {
			r.events("0")
		}
	}
	res := r.ladder().Run(context.Background(), ladderSpec(), 60*time.Second)
	if res.Verdict != StopConfirmed || res.Schema != SchemaStopV2 {
		t.Fatalf("%+v", res)
	}
	if got := stepNames(res); !eq(got, []string{"SIGNALED", "GRACE", "PANES", "CONFIRMED"}) {
		t.Fatalf("steps %v", got)
	}
	if killed(r) {
		t.Fatal("cgroup.kill written although the cgroup emptied within grace")
	}
	if !r.called("systemctl --user stop agent-agent_p_0001.slice") {
		t.Fatalf("no cleanup stop: %v", r.calls)
	}
	if !strings.Contains(res.Reason, "within grace") {
		t.Fatalf("reason %q", res.Reason)
	}
}

// Still populated after the grace: KILLED writes 1 to cgroup.kill, then the
// read of populated 0 confirms.
func TestLadderKilledThenConfirmed(t *testing.T) {
	r := newLadderRig(t)
	l := r.ladder()
	l.WriteFile = func(p string, b []byte) error {
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return err
		}
		r.events("0") // the kernel empties the cgroup on cgroup.kill
		return nil
	}
	res := l.Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopConfirmed {
		t.Fatalf("%+v", res)
	}
	if got := stepNames(res); !eq(got, []string{"SIGNALED", "GRACE", "KILLED", "PANES", "CONFIRMED"}) {
		t.Fatalf("steps %v", got)
	}
	if !killed(r) {
		t.Fatal("cgroup.kill not written")
	}
	// the grace was waited out before the kill: 5 one-second polls
	if r.sleeps < 5 {
		t.Fatalf("only %d polls before the kill", r.sleeps)
	}
}

// Populated after the kill window too: UNKNOWN, never CONFIRMED.
func TestLadderStillPopulatedAfterKillIsUnknown(t *testing.T) {
	r := newLadderRig(t)
	res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopUnknown {
		t.Fatalf("%+v", res)
	}
	if got := stepNames(res); !eq(got, []string{"SIGNALED", "GRACE", "KILLED", "UNKNOWN"}) {
		t.Fatalf("steps %v", got)
	}
	if !strings.Contains(res.Reason, "still populated") {
		t.Fatalf("reason %q", res.Reason)
	}
	if r.called("systemctl --user stop") {
		t.Fatal("cleanup stop ran on an unproven stop")
	}
}

// cgroup.events cannot be read: UNKNOWN, nothing is killed blind.
func TestLadderUnreadableEventsIsUnknown(t *testing.T) {
	r := newLadderRig(t)
	if err := os.Remove(filepath.Join(r.dir, "cgroup.events")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r.dir, "cgroup.events"), 0o755); err != nil { // a directory reads as an error, not ENOENT
		t.Fatal(err)
	}
	res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopUnknown || !strings.Contains(res.Reason, "unreadable") {
		t.Fatalf("%+v", res)
	}
	if killed(r) {
		t.Fatal("cgroup.kill written although cgroup.events was unreadable")
	}
	// a garbled file is unread too
	r2 := newLadderRig(t)
	if err := os.WriteFile(filepath.Join(r2.dir, "cgroup.events"), []byte("frozen 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := r2.ladder().Run(context.Background(), ladderSpec(), 5*time.Second); res.Verdict != StopUnknown {
		t.Fatalf("garbled events: %+v", res)
	}
}

// Unit inactive and cgroup directory absent: CONFIRMED with detail absent, and
// nothing is signalled.
func TestLadderAbsent(t *testing.T) {
	r := newLadderRig(t)
	r.active = "inactive"
	if err := os.RemoveAll(r.dir); err != nil {
		t.Fatal(err)
	}
	res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopConfirmed || res.Reason != "absent" {
		t.Fatalf("%+v", res)
	}
	if r.called("kill") {
		t.Fatal("signalled an absent slice")
	}
	// inactive with no ControlGroup at all is absent as well
	r2 := newLadderRig(t)
	r2.active, r2.cg = "inactive", ""
	if res := r2.ladder().Run(context.Background(), ladderSpec(), 5*time.Second); res.Verdict != StopConfirmed || res.Reason != "absent" {
		t.Fatalf("%+v", res)
	}
	// active but no ControlGroup is UNKNOWN, not absent
	r3 := newLadderRig(t)
	r3.cg = ""
	if res := r3.ladder().Run(context.Background(), ladderSpec(), 5*time.Second); res.Verdict != StopUnknown {
		t.Fatalf("%+v", res)
	}
}

// Inactive but its cgroup directory is still there: the directory is read, not
// trusted away.
func TestLadderInactiveWithLiveCgroupIsNotAbsent(t *testing.T) {
	r := newLadderRig(t)
	r.active = "inactive"
	res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Reason == "absent" {
		t.Fatalf("a populated cgroup read as absent: %+v", res)
	}
	if res.Verdict != StopUnknown {
		t.Fatalf("%+v", res)
	}
}

// The cgroup disappears while polling and the unit reads inactive: absent. If
// the unit is not inactive the vanished directory is UNKNOWN.
func TestLadderCgroupVanishesWhilePolling(t *testing.T) {
	r := newLadderRig(t)
	r.onSleep = func(n int) {
		if n == 1 {
			_ = os.RemoveAll(r.dir)
			r.mu.Lock()
			r.active = "inactive"
			r.mu.Unlock()
		}
	}
	res := r.ladder().Run(context.Background(), ladderSpec(), 30*time.Second)
	if res.Verdict != StopConfirmed || res.Reason != "absent" {
		t.Fatalf("%+v", res)
	}
	r2 := newLadderRig(t)
	r2.onSleep = func(n int) {
		if n == 1 {
			_ = os.RemoveAll(r2.dir)
		}
	}
	if res := r2.ladder().Run(context.Background(), ladderSpec(), 30*time.Second); res.Verdict != StopUnknown {
		t.Fatalf("vanished cgroup under an active unit: %+v", res)
	}
}

// A ControlGroup that is not the placement slice's own is refused before
// anything is signalled or written.
func TestLadderRefusesForeignControlGroup(t *testing.T) {
	for _, cg := range []string{"/user.slice/user-1000.slice/agent.slice", "relative/agent-agent_p_0001.slice", "/a/../agent-agent_p_0001.slice"} {
		r := newLadderRig(t)
		r.cg = cg
		res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
		if res.Verdict != StopUnknown {
			t.Fatalf("%q: %+v", cg, res)
		}
		if r.called("kill") || killed(r) {
			t.Fatalf("%q: acted on a foreign cgroup", cg)
		}
	}
}

// show failures and a failed SIGTERM: show is UNKNOWN; the signal failing only
// means the kernel read decides after the grace.
func TestLadderCommandErrors(t *testing.T) {
	r := newLadderRig(t)
	r.errs["systemctl --user show -p ActiveState --value agent-agent_p_0001.slice"] = errors.New("bus down")
	if res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second); res.Verdict != StopUnknown || !strings.Contains(res.Reason, "bus down") {
		t.Fatalf("%+v", res)
	}
	r2 := newLadderRig(t)
	r2.errs["systemctl --user kill --kill-whom=all --signal=SIGTERM agent-agent_p_0001.slice"] = errors.New("exit 1")
	r2.events("0")
	res := r2.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopConfirmed || !strings.Contains(res.Steps[0].Detail, "kill failed") {
		t.Fatalf("%+v", res)
	}
	// a failed cleanup stop does not undo the kernel's answer
	r3 := newLadderRig(t)
	r3.events("0")
	r3.errs["systemctl --user stop agent-agent_p_0001.slice"] = errors.New("exit 1")
	res = r3.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopConfirmed || !strings.Contains(res.Reason, "cleanup systemctl stop failed") {
		t.Fatalf("%+v", res)
	}
}

// The context ending mid-grace is UNKNOWN.
func TestLadderContextEndIsUnknown(t *testing.T) {
	r := newLadderRig(t)
	l := r.ladder()
	l.Sleep = func(ctx context.Context, d time.Duration) error { return context.Canceled }
	res := l.Run(context.Background(), ladderSpec(), 30*time.Second)
	if res.Verdict != StopUnknown || !strings.Contains(res.Reason, "interrupted") {
		t.Fatalf("%+v", res)
	}
}

const escapedCG = "/user.slice/user-1000.slice/user@1000.service/app.slice/tmux-spawn-1.scope"

// The slice cgroup reads populated 0 but tmux still lists a live pane pid (a
// launch that escaped the slice): UNKNOWN naming the pid and its cgroup, no
// cleanup stop, and a PANES step.
func TestLadderEscapedPaneIsUnknownAfterEmptyCgroup(t *testing.T) {
	r := newLadderRig(t)
	r.events("0")
	r.panes, r.paneCG = []int{4242}, escapedCG
	res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopUnknown {
		t.Fatalf("%+v", res)
	}
	if !strings.Contains(res.Reason, "4242") || !strings.Contains(res.Reason, escapedCG) {
		t.Fatalf("reason does not name the pid and its cgroup: %q", res.Reason)
	}
	if got := stepNames(res); !eq(got, []string{"SIGNALED", "GRACE", "PANES", "UNKNOWN"}) {
		t.Fatalf("steps %v", got)
	}
	if r.called("systemctl --user stop") {
		t.Fatal("cleanup stop ran although a pane is alive")
	}
}

// After cgroup.kill empties the slice an escaped pane still blocks CONFIRMED.
func TestLadderEscapedPaneAfterKillIsUnknown(t *testing.T) {
	r := newLadderRig(t)
	r.panes, r.paneCG = []int{4242}, escapedCG
	l := r.ladder()
	l.WriteFile = func(p string, b []byte) error {
		r.events("0")
		return nil
	}
	res := l.Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopUnknown || !strings.Contains(res.Reason, "4242") {
		t.Fatalf("%+v", res)
	}
}

// The absent exit is checked too: an absent slice with a live pane is UNKNOWN,
// and an absent slice with the tmux server gone stays CONFIRMED absent.
func TestLadderAbsentWithEscapedPaneIsUnknown(t *testing.T) {
	r := newLadderRig(t)
	r.active = "inactive"
	if err := os.RemoveAll(r.dir); err != nil {
		t.Fatal(err)
	}
	r.panes, r.paneCG = []int{4242}, escapedCG
	res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopUnknown || !strings.Contains(res.Reason, "4242") {
		t.Fatalf("%+v", res)
	}
	if got := stepNames(res); !eq(got, []string{"PANES", "UNKNOWN"}) {
		t.Fatalf("steps %v", got)
	}
	// vanishes while polling, pane still listed
	r2 := newLadderRig(t)
	r2.panes, r2.paneCG = []int{7}, escapedCG
	r2.onSleep = func(n int) {
		if n == 1 {
			_ = os.RemoveAll(r2.dir)
			r2.mu.Lock()
			r2.active = "inactive"
			r2.mu.Unlock()
		}
	}
	if res := r2.ladder().Run(context.Background(), ladderSpec(), 30*time.Second); res.Verdict != StopUnknown {
		t.Fatalf("vanished with a live pane: %+v", res)
	}
}

// A tmux server that is gone (list-panes fails) and one that lists nothing both
// read as no panes: the CONFIRMED cases above keep their verdicts, with a PANES
// step. A listed pid whose cgroup cannot be read is still UNKNOWN.
func TestLadderGoneTmuxKeepsConfirmed(t *testing.T) {
	r := newLadderRig(t)
	r.events("0")
	r.panes = []int{} // server up, no panes: prints nothing
	res := r.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopConfirmed {
		t.Fatalf("empty list-panes: %+v", res)
	}
	r2 := newLadderRig(t)
	r2.events("0") // r2.panes nil: list-panes fails
	res = r2.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopConfirmed || res.Steps[len(res.Steps)-2].Step != StopPanes {
		t.Fatalf("gone tmux: %+v", res)
	}
	r3 := newLadderRig(t)
	r3.events("0")
	r3.panes = []int{9}
	r3.errs["cat /proc/9/cgroup"] = errors.New("no such process")
	res = r3.ladder().Run(context.Background(), ladderSpec(), 5*time.Second)
	if res.Verdict != StopUnknown || !strings.Contains(res.Reason, "unreadable cgroup") {
		t.Fatalf("unreadable pane cgroup: %+v", res)
	}
}
