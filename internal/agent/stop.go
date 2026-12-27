package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The confirmed-termination ladder. Stop, the v1
// primitive, reports "stopped" from the exit code of systemctl; the ladder
// reports it from the kernel: a read of the placement cgroup's cgroup.events
// that says "populated 0". Anything it could not read is UNKNOWN, and UNKNOWN is
// never CONFIRMED.

// SchemaStopV2 is the reply of `fleet-host-agent stop --ladder`.
const SchemaStopV2 = "fleet.stop.v2"

// Ladder step names and verdicts. The controller adds REQUESTED itself; the
// agent reports the rest.
const (
	StopSignaled  = "SIGNALED"
	StopGrace     = "GRACE"
	StopPanes     = "PANES"
	StopKilled    = "KILLED"
	StopConfirmed = "CONFIRMED"
	StopUnknown   = "UNKNOWN"
)

// Ladder bounds and defaults.
const (
	StopGraceMin       = 5 * time.Second
	StopGraceMax       = 600 * time.Second
	StopGraceDefault   = 60 * time.Second
	StopKillWindow     = 10 * time.Second
	StopPollEvery      = time.Second
	DefaultCgroupRoot  = "/sys/fs/cgroup"
	stopDetailMaxBytes = 300
)

// StopStep is one rung the ladder reached.
type StopStep struct {
	Step   string    `json:"step"`
	At     time.Time `json:"at"`
	Detail string    `json:"detail,omitempty"`
}

// StopResult is the fleet.stop.v2 reply. Verdict is CONFIRMED or UNKNOWN; the
// last step carries the same word. Reason repeats that step's detail.
type StopResult struct {
	Schema  string     `json:"schema"`
	Unit    string     `json:"unit"`
	Slice   string     `json:"slice"`
	Verdict string     `json:"verdict"`
	Reason  string     `json:"reason,omitempty"`
	Cgroup  string     `json:"cgroup,omitempty"`
	Steps   []StopStep `json:"steps"`
}

// Ladder runs the stop ladder for one placement. Zero values of the optional
// fields are the real host: tests set them.
type Ladder struct {
	Runner Runner
	// Root is the cgroup2 mount (default /sys/fs/cgroup).
	Root string
	Now  func() time.Time
	// Sleep waits d or until ctx ends; it returns ctx.Err() in that case.
	Sleep      func(ctx context.Context, d time.Duration) error
	Poll       time.Duration // default StopPollEvery
	KillWindow time.Duration // default StopKillWindow
	ReadFile   func(path string) ([]byte, error)
	WriteFile  func(path string, data []byte) error
	Stat       func(path string) (os.FileInfo, error)
}

func (l Ladder) root() string {
	if l.Root != "" {
		return l.Root
	}
	return DefaultCgroupRoot
}

func (l Ladder) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l Ladder) sleep(ctx context.Context, d time.Duration) error {
	if l.Sleep != nil {
		return l.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (l Ladder) poll() time.Duration {
	if l.Poll > 0 {
		return l.Poll
	}
	return StopPollEvery
}

func (l Ladder) killWindow() time.Duration {
	if l.KillWindow > 0 {
		return l.KillWindow
	}
	return StopKillWindow
}

func (l Ladder) readFile(p string) ([]byte, error) {
	if l.ReadFile != nil {
		return l.ReadFile(p)
	}
	return os.ReadFile(p)
}

func (l Ladder) writeFile(p string, b []byte) error {
	if l.WriteFile != nil {
		return l.WriteFile(p, b)
	}
	// cgroup.kill exists already; never create a file in a cgroup directory.
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

func (l Ladder) stat(p string) (os.FileInfo, error) {
	if l.Stat != nil {
		return l.Stat(p)
	}
	return os.Stat(p)
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > stopDetailMaxBytes {
		return s[:stopDetailMaxBytes] + "..."
	}
	return s
}

// cgroupDir turns systemd's ControlGroup value ("/user.slice/.../x.slice")
// into a directory under the cgroup root. It refuses a value that is not
// absolute, climbs out of the root, or does not end in the placement slice:
// cgroup.kill is never written to a cgroup that is not the placement's own.
func (l Ladder) cgroupDir(cg, slice string) (string, error) {
	if !strings.HasPrefix(cg, "/") {
		return "", fmt.Errorf("ControlGroup %q is not absolute", cg)
	}
	if strings.Contains(cg, "..") {
		return "", fmt.Errorf("ControlGroup %q contains ..", cg)
	}
	clean := filepath.Clean(cg)
	if filepath.Base(clean) != slice {
		return "", fmt.Errorf("ControlGroup %q does not end in %s", cg, slice)
	}
	return filepath.Join(l.root(), clean), nil
}

// populated reads <dir>/cgroup.events. A missing directory is fs.ErrNotExist.
func (l Ladder) populated(dir string) (bool, error) {
	b, err := l.readFile(filepath.Join(dir, "cgroup.events"))
	if err != nil {
		return false, err
	}
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if len(f) == 2 && f[0] == "populated" {
			switch f[1] {
			case "0":
				return false, nil
			case "1":
				return true, nil
			}
			return false, fmt.Errorf("cgroup.events: populated %q", f[1])
		}
	}
	return false, errors.New("cgroup.events has no populated line")
}

func (l Ladder) show(ctx context.Context, slice, prop string) (string, error) {
	out, err := l.Runner.Run(ctx, "systemctl", "--user", "show", "-p", prop, "--value", slice)
	if err != nil {
		return "", fmt.Errorf("systemctl show %s %s: %w", prop, slice, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Run walks the ladder for s with the given grace and always returns a result;
// it never returns CONFIRMED without a read of "populated 0" or the absent
// proof (unit inactive and cgroup directory gone).
func (l Ladder) Run(ctx context.Context, s LaunchSpec, grace time.Duration) StopResult {
	slice := s.PlacementSlice()
	res := StopResult{Schema: SchemaStopV2, Unit: s.Unit(), Slice: slice, Verdict: StopUnknown, Steps: []StopStep{}}
	add := func(step, detail string) {
		res.Steps = append(res.Steps, StopStep{Step: step, At: l.now().UTC(), Detail: clip(detail)})
	}
	finish := func(verdict, detail string) StopResult {
		res.Verdict = verdict
		res.Reason = clip(detail)
		add(verdict, detail)
		return res
	}

	active, err := l.show(ctx, slice, "ActiveState")
	if err != nil {
		return finish(StopUnknown, err.Error())
	}
	cg, err := l.show(ctx, slice, "ControlGroup")
	if err != nil {
		return finish(StopUnknown, err.Error())
	}
	var dir string
	if cg != "" {
		if dir, err = l.cgroupDir(cg, slice); err != nil {
			return finish(StopUnknown, err.Error())
		}
		res.Cgroup = cg
	}
	if active == "inactive" {
		if dir == "" {
			return l.confirmAbsent(ctx, s, add, finish)
		}
		if _, serr := l.stat(dir); errors.Is(serr, fs.ErrNotExist) {
			return l.confirmAbsent(ctx, s, add, finish)
		}
	}
	if dir == "" {
		return finish(StopUnknown, "unit is "+active+" but systemd reports no ControlGroup")
	}

	if _, err := l.Runner.Run(ctx, "systemctl", "--user", "kill", "--kill-whom=all", "--signal=SIGTERM", slice); err != nil {
		add(StopSignaled, "systemctl kill failed: "+err.Error())
	} else {
		add(StopSignaled, "SIGTERM to every process in "+slice)
	}

	start := l.now()
	add(StopGrace, fmt.Sprintf("polling cgroup.events up to %s", grace))
	switch v, detail := l.await(ctx, slice, dir, start.Add(grace)); v {
	case awaitEmpty:
		return l.settle(ctx, s, add, finish, "populated 0 after "+l.now().Sub(start).Round(time.Second).String()+" (within grace)")
	case awaitUnread:
		return finish(StopUnknown, detail)
	case awaitAbsent:
		return l.confirmAbsent(ctx, s, add, finish)
	}

	// Still populated after the grace: the kernel kills the whole cgroup.
	if err := l.writeFile(filepath.Join(dir, "cgroup.kill"), []byte("1")); err != nil {
		add(StopKilled, "cgroup.kill write failed: "+err.Error())
		return finish(StopUnknown, "cgroup.kill write failed: "+err.Error())
	}
	add(StopKilled, "1 written to cgroup.kill")
	killAt := l.now()
	switch v, detail := l.await(ctx, slice, dir, killAt.Add(l.killWindow())); v {
	case awaitEmpty:
		return l.settle(ctx, s, add, finish, "populated 0 after cgroup.kill")
	case awaitAbsent:
		return l.confirmAbsent(ctx, s, add, finish)
	case awaitUnread:
		return finish(StopUnknown, detail)
	}
	return finish(StopUnknown, fmt.Sprintf("still populated %s after cgroup.kill", l.killWindow()))
}

const (
	awaitEmpty = iota
	awaitStill
	awaitUnread
	awaitAbsent
)

// await polls cgroup.events until populated 0, the deadline, a read failure or
// the cgroup's disappearance. A vanished directory counts as absent only when
// the unit is inactive too; otherwise it is unread.
func (l Ladder) await(ctx context.Context, slice, dir string, deadline time.Time) (int, string) {
	for {
		p, err := l.populated(dir)
		switch {
		case err != nil && errors.Is(err, fs.ErrNotExist):
			if st, serr := l.show(ctx, slice, "ActiveState"); serr == nil && st == "inactive" {
				return awaitAbsent, ""
			}
			return awaitUnread, "cgroup.events is gone but the unit is not inactive: " + err.Error()
		case err != nil:
			return awaitUnread, "cgroup.events unreadable: " + err.Error()
		case !p:
			return awaitEmpty, ""
		}
		if !l.now().Before(deadline) {
			return awaitStill, ""
		}
		if err := l.sleep(ctx, l.poll()); err != nil {
			return awaitUnread, "ladder interrupted: " + err.Error()
		}
	}
}

// panesAlive is the last check before any CONFIRMED: the kernel read says the
// placement cgroup is empty, but a pane that escaped the slice (launch reported
// START_UNKNOWN, cgroup-escape) is invisible to that read. It lists the
// placement tmux panes and reports a pid still listed. A tmux server that is
// gone (list-panes fails or prints nothing) reads as no panes, as panePids does
// at launch. It records one PANES step and returns the detail of the first pid
// when a pane is still there.
func (l Ladder) panesAlive(ctx context.Context, s LaunchSpec, add func(string, string)) (string, bool) {
	pids := panePids(ctx, l.Runner, s.TmuxSession())
	if len(pids) == 0 {
		add(StopPanes, "no panes listed by tmux -L "+s.TmuxSession())
		return "", false
	}
	obs, _ := checkCgroups(ctx, l.Runner, s.PlacementSlice(), pids[:1])
	where := "an unreadable cgroup"
	if len(obs) > 0 && obs[0].Path != "" {
		where = "cgroup " + obs[0].Path
	}
	detail := fmt.Sprintf("pane pid %d is still listed by tmux -L %s in %s (%d pane pid(s) listed); a process outside the slice may be running", pids[0], s.TmuxSession(), where, len(pids))
	add(StopPanes, detail)
	return detail, true
}

// confirmAbsent is the CONFIRMED of an absent slice, after the pane check.
func (l Ladder) confirmAbsent(ctx context.Context, s LaunchSpec, add func(string, string), finish func(string, string) StopResult) StopResult {
	if detail, alive := l.panesAlive(ctx, s, add); alive {
		return finish(StopUnknown, "slice absent but "+detail)
	}
	return finish(StopConfirmed, "absent")
}

// settle is the cleanup after a read of populated 0: systemctl stop removes the
// unit. Its failure does not undo the kernel's answer; it is noted. A pane still
// listed turns the verdict into UNKNOWN before anything is cleaned up.
func (l Ladder) settle(ctx context.Context, s LaunchSpec, add func(string, string), finish func(string, string) StopResult, detail string) StopResult {
	if pd, alive := l.panesAlive(ctx, s, add); alive {
		return finish(StopUnknown, detail+" but "+pd)
	}
	if _, err := l.Runner.Run(ctx, "systemctl", "--user", "stop", s.PlacementSlice()); err != nil {
		detail += "; cleanup systemctl stop failed: " + err.Error()
	}
	return finish(StopConfirmed, detail)
}
