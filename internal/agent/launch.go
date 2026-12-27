package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// ErrNotImplemented marks a stub a lane replaces whole-file.
var ErrNotImplemented = errors.New("agent: not implemented")

var (
	placementRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{3,63}$`)
	envKeyRe    = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	longRunRe   = regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`)
	// opRefRe is the only shape the op:// exemption accepts: a bare reference,
	// no whitespace, so "op://x BEGIN ..." cannot ride on the prefix.
	opRefRe = regexp.MustCompile(`^op://[A-Za-z0-9._~-]+(/[A-Za-z0-9._~ -]+){2,3}$`)
)

// launchNow is the clock used for StartedAt; tests replace it.
var launchNow = time.Now

// IsOpRef reports whether v is a well-formed op:// reference, the only form a
// secret may take in a placement's env.
func IsOpRef(v string) bool { return opRefRe.MatchString(v) }

// HasSecretRefs reports whether any env value of s starts with op://. The
// prefix, not the strict IsOpRef shape, decides: a vault name with a space
// ("Service Credentials") is still a reference that must not reach the scope
// unresolved, and op run fails closed on one it cannot resolve.
func (s LaunchSpec) HasSecretRefs() bool {
	for _, v := range s.Env {
		if strings.HasPrefix(v, "op://") {
			return true
		}
	}
	return false
}

func (s LaunchSpec) SecretEnvKeys() []string {
	var keys []string
	for k, v := range s.Env {
		if strings.HasPrefix(v, "op://") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// opSAStatus is the launch preflight for a spec with secret references:
// the shared readiness rule on the live host. Tests replace it.
var opSAStatus = func() (ready, reason, bin string) {
	o := probe.Options{}
	return probe.OpSAStatus(probe.RealSource{Root: "/"}, os.Getenv("HOME"), probe.ToolSearchDirs(o), os.Getuid())
}

// secretWrap runs cmd under `op-sa run`, which resolves the op:// references
// in its environment into the child's and nothing else. `env -u` drops
// the service-account token op run would otherwise hand to the child: a
// placed command gets the resolved values, never op access. An agent keeps
// its terminal (--no-masking: masking pipes stdout, observed); a job's output is masked.
func secretWrap(s LaunchSpec, cmd []string) []string {
	bin := s.OpSABin
	if bin == "" {
		bin = probe.OpSABin
	}
	if filepath.Base(bin) == probe.HgSecretBin {
		return append([]string{bin, "--run", strings.Join(s.SecretEnvKeys(), ","), "--"}, cmd...)
	}
	w := []string{bin, "run"}
	if s.Kind == KindAgent {
		w = append(w, "--no-masking")
	}
	w = append(w, "--", "env", "-u", "OP_SERVICE_ACCOUNT_TOKEN")
	return append(w, cmd...)
}

// looksLikeCredential reports whether an env value resembles a secret. An
// op:// reference is the expected form and is never a credential.
func looksLikeCredential(v string) bool {
	if strings.HasPrefix(v, "op://") {
		// a well-formed reference is never a credential; anything else that
		// merely starts with op:// falls through to every other check
		if opRefRe.MatchString(v) {
			return false
		}
	}
	for _, p := range []string{"sk-", "ghp_", "github_pat_", "AKIA", "xox"} {
		if strings.HasPrefix(v, p) {
			return true
		}
	}
	if strings.Contains(v, "BEGIN ") {
		return true
	}
	return longRunRe.MatchString(v)
}

// Validate checks a LaunchSpec and returns the reason it is refused, or "".
// The first failing rule wins, in the order the rules are listed.
// A reason names the field (and an env key) but never echoes an env value.
func Validate(s LaunchSpec) string {
	if s.Schema != SchemaLaunch {
		return "schema must be " + SchemaLaunch
	}
	if s.Kind != KindAgent && s.Kind != KindJob {
		return "kind must be agent or job"
	}
	if !placementRe.MatchString(s.PlacementID) {
		return "placement_id must match ^[a-z0-9][a-z0-9-]{3,63}$"
	}
	if len(s.Cmd) == 0 {
		return "cmd is empty"
	}
	for i, c := range s.Cmd {
		if c == "" {
			return fmt.Sprintf("cmd[%d] is empty", i)
		}
	}
	if s.Cwd != "" && !strings.HasPrefix(s.Cwd, "/") {
		return "cwd must be an absolute path"
	}
	if s.MemoryMaxBytes < 0 {
		return "memory_max_bytes must not be negative"
	}
	if s.MemoryHighBytes < 0 {
		return "memory_high_bytes must not be negative"
	}
	if s.MemoryMaxBytes > 0 && s.MemoryHighBytes > 0 && s.MemoryHighBytes > s.MemoryMaxBytes {
		return "memory_high_bytes must not exceed memory_max_bytes"
	}
	if s.TasksMax < 0 {
		return "tasks_max must not be negative"
	}
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !envKeyRe.MatchString(k) {
			return fmt.Sprintf("env key %q must match ^[A-Z_][A-Z0-9_]*$", k)
		}
	}
	for _, k := range keys {
		// Every OP_* variable steers the 1Password CLI (identity, token
		// file, Connect server, masking). The launcher pins the identity; a
		// request may not choose another one.
		if strings.HasPrefix(k, "OP_") {
			return fmt.Sprintf("env %s is reserved: the launcher sets the 1Password identity", k)
		}
	}
	for _, k := range keys {
		if looksLikeCredential(s.Env[k]) {
			return fmt.Sprintf("env %s value looks like a credential; pass an op:// reference", k)
		}
	}
	if err := accounting.ValidateArtifactURL(s.ArtifactURL); err != nil {
		return err.Error()
	}
	if s.GateRepo != "" || s.GateHead != "" {
		if s.Kind != KindJob {
			return "gate_repo and gate_head are for a job only"
		}
		if err := accounting.ValidateGateRequest(s.GateRepo, s.GateHead); err != nil {
			return err.Error()
		}
	}
	if s.RuntimeMaxS != 0 {
		ceiling := ScopeRuntimeMax // a job (kind is checked above)
		if s.Kind == KindAgent {
			ceiling = AgentRuntimeCeiling
		}
		if s.RuntimeMaxS < MinRuntimeMaxS || time.Duration(s.RuntimeMaxS)*time.Second > ceiling {
			return fmt.Sprintf("runtime_max_s must be %d..%d for kind %s", MinRuntimeMaxS, int(ceiling/time.Second), s.Kind)
		}
	}
	if s.SpendBinding != nil {
		if err := s.SpendBinding.Validate(); err != nil {
			return "spend_binding: " + err.Error()
		}
		if _, set := s.Env[SpendReportEnv]; set {
			return "env " + SpendReportEnv + " is reserved for the spend report path"
		}
	}
	return ""
}

// shellQuote single-quotes one word for a POSIX shell.
func shellQuote(w string) string {
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}

// resourceProps are the cgroup properties of a spec, applied to both the
// per-placement slice (binding) and the launch scope (informational).
func resourceProps(s LaunchSpec) []string {
	memMax := s.MemoryMaxBytes
	if memMax == 0 {
		memMax = DefaultMemoryMax
	}
	memHigh := s.MemoryHighBytes
	if memHigh == 0 {
		memHigh = DefaultMemoryHigh
	}
	tasks := s.TasksMax
	if tasks == 0 {
		tasks = DefaultTasksMax
	}
	props := []string{
		"MemoryMax=" + strconv.FormatInt(memMax, 10),
		"MemoryHigh=" + strconv.FormatInt(memHigh, 10),
		"TasksMax=" + strconv.Itoa(tasks),
		// Per-placement IO counters for the ledger and metrics.
		"IOAccounting=yes",
	}
	if s.Kind == KindJob {
		props = append(props, "CPUWeight="+strconv.Itoa(JobCPUWeight), "IOWeight="+strconv.Itoa(JobIOWeight))
	}
	return props
}

// sliceArgv builds the systemctl set-property argv that caps the placement
// slice before anything is launched into it. --runtime: the drop-in lives
// under /run and vanishes at logout, like the scope.
func sliceArgv(s LaunchSpec) []string {
	return append([]string{"systemctl", "--user", "set-property", "--runtime", s.PlacementSlice()}, resourceProps(s)...)
}

// launchArgv builds the exact systemd-run argv for a valid spec.
func launchArgv(s LaunchSpec) []string {
	slice := s.PlacementSlice()
	memMax := s.MemoryMaxBytes
	if memMax == 0 {
		memMax = DefaultMemoryMax
	}
	memHigh := s.MemoryHighBytes
	if memHigh == 0 {
		memHigh = DefaultMemoryHigh
	}
	tasks := s.TasksMax
	if tasks == 0 {
		tasks = DefaultTasksMax
	}
	argv := []string{
		"systemd-run", "--user", "--scope",
		"--unit=" + s.Unit(),
		"--slice=" + slice,
		"-p", "MemoryMax=" + strconv.FormatInt(memMax, 10),
		"-p", "MemoryHigh=" + strconv.FormatInt(memHigh, 10),
		"-p", "TasksMax=" + strconv.Itoa(tasks),
		// a hard ceiling on the tmux server scope (the renewable soft deadline
		// is the controller's stop; set-property cannot extend a scope's
		// RuntimeMaxSec after creation) and a 60 s stop window instead of 90 s.
		// Accepted by systemd 261/262 user managers on the fleet hosts probed. Panes in tmux-spawn-*.scope keep the manager's default
		// stop timeout; Stop stops the whole slice.
		"-p", "RuntimeMaxSec=" + strconv.Itoa(int(s.scopeRuntimeMax()/time.Second)),
		"-p", "TimeoutStopSec=" + strconv.Itoa(int(ScopeTimeoutStop/time.Second)),
	}
	if s.Kind == KindJob {
		argv = append(argv,
			"-p", "CPUWeight="+strconv.Itoa(JobCPUWeight),
			"-p", "IOWeight="+strconv.Itoa(JobIOWeight))
	} else {
		// systemd-oomd picks a job before an agent. "kill" is not a valid value.
		argv = append(argv, "-p", "ManagedOOMPreference=avoid")
	}
	if s.Cwd != "" {
		argv = append(argv, "--working-directory="+s.Cwd)
	}
	argv = append(argv, "--", "env")
	if _, set := s.Env["PATH"]; s.Path != "" && !set {
		// Before the caller's env: a request that names PATH keeps its own.
		argv = append(argv, "PATH="+s.Path)
	}
	hgSecret := filepath.Base(s.OpSABin) == probe.HgSecretBin
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if hgSecret && strings.HasPrefix(s.Env[k], "op://") {
			continue
		}
		argv = append(argv, k+"="+s.Env[k])
	}
	if s.SpendBinding != nil && s.StateDir != "" {
		// After the caller's env so nothing overrides it (Validate also refuses it).
		argv = append(argv, SpendReportEnv+"="+SpendReportPath(s.StateDir, s.PlacementID))
	}
	secrets := s.HasSecretRefs()
	if secrets && !hgSecret {
		// After the caller's env; Validate refuses every OP_* key.
		argv = append(argv, "OP_SA_NAME="+probe.OpSAIdentity)
	}
	command := s.Cmd
	if s.Kind == KindAgent {
		command = withInboundAccept(command)
		if secrets {
			command = secretWrap(s, command)
		}
	}
	if s.Kind == KindJob {
		command = []string{"fleet-host-agent", "job-exec", "--placement-id", s.PlacementID}
		if s.StateDir != "" {
			command = append(command, "--state-dir", s.StateDir)
		}
		if s.ArtifactURL != nil {
			command = append(command, "--artifact-url", *s.ArtifactURL)
		}
		if s.GateRepo != "" {
			command = append(command, "--gate-repo", s.GateRepo, "--gate-head", s.GateHead)
		}
		command = append(command, "--")
		if secrets {
			command = append(command, secretWrap(s, s.Cmd)...)
		} else {
			command = append(command, s.Cmd...)
		}
	}
	quoted := make([]string, len(command))
	for i, c := range command {
		quoted[i] = shellQuote(c)
	}
	// -L puts the tmux server on its own socket so it starts inside this
	// scope; without it new-session would reuse the user's server and the
	// scope's MemoryMax would bind nothing.
	// -f /dev/null: the user's tmux.conf is not loaded. Observed: with it, exit-empty off kept the server (and the
	// scope) alive after the command exited, so a finished job never read as
	// finished. The session NAME is still not stable (the claude launcher
	// renames it to the cwd basename), so nothing here targets -t <session>:
	// panes are read from the -L socket.
	argv = append(argv, "tmux", "-f", "/dev/null", "-L", s.TmuxSession(), "new-session", "-d", "-s", s.TmuxSession(), strings.Join(quoted, " "))
	return argv
}

// InboundAcceptSettings is the --settings value a placed claude agent starts
// with: an unattended (bypass) receiver otherwise holds relay messages until a
// person answers (docs cross-session-messaging, "Non-interactive sessions").
const InboundAcceptSettings = `{"crossSessionInbound":"accept"}`

// withInboundAccept adds --settings InboundAcceptSettings after a bare claude
// binary. A command that already passes --settings, or is not claude (a
// launcher, codex), is returned unchanged: the caller's choice wins.
func withInboundAccept(cmd []string) []string {
	if len(cmd) == 0 || filepath.Base(cmd[0]) != "claude" {
		return cmd
	}
	for _, a := range cmd[1:] {
		if a == "--settings" || strings.HasPrefix(a, "--settings=") {
			return cmd
		}
	}
	out := make([]string, 0, len(cmd)+2)
	out = append(out, cmd[0], "--settings", InboundAcceptSettings)
	return append(out, cmd[1:]...)
}

// checkCgroups reads each pane pid's cgroup (through the runner, so a dry run
// reads nothing) and reports whether it sits under the placement slice. A pid
// whose cgroup cannot be read is recorded as unread, never as an escape.
func checkCgroups(ctx context.Context, r Runner, slice string, pids []int) ([]CgroupObs, []CgroupObs) {
	var obs, escaped []CgroupObs
	for _, p := range pids {
		o := CgroupObs{Pid: p}
		out, err := r.Run(ctx, "cat", "/proc/"+strconv.Itoa(p)+"/cgroup")
		if err != nil {
			o.Verdict = "unread"
			obs = append(obs, o)
			continue
		}
		for _, ln := range strings.Split(string(out), "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(ln), "0::"); ok {
				o.Path = rest
			}
		}
		switch {
		case o.Path == "":
			o.Verdict = "unread"
		case strings.Contains(o.Path+"/", "/"+slice+"/"):
			o.Verdict = "under"
		default:
			o.Verdict = "escaped"
			escaped = append(escaped, o)
		}
		obs = append(obs, o)
	}
	return obs, escaped
}

// parsePids reads one integer pid per line; unparsable lines are skipped.
func parsePids(out []byte) []int {
	var pids []int
	for _, ln := range strings.Split(string(out), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		if n, err := strconv.Atoi(ln); err == nil {
			pids = append(pids, n)
		}
	}
	return pids
}

// Launch runs the spec under systemd-run --user --scope with tmux holding the
// pty and reports the scope's state and pids. It never kills anything.
// A refused spec is a result (State "refused", nil error), not an error.
func Launch(ctx context.Context, r Runner, s LaunchSpec) (LaunchResult, error) {
	res := LaunchResult{Schema: SchemaLaunch, Unit: s.Unit()}
	if reason := Validate(s); reason != "" {
		res.State = "refused"
		res.Reason = reason
		return res, nil
	}
	if s.SpendBinding != nil && !filepath.IsAbs(s.StateDir) {
		res.State = "refused"
		res.Reason = "spend_binding requires an absolute state_dir (fleet-host-agent launch fills it)"
		return res, nil
	}
	if s.HasSecretRefs() {
		// Nothing launches with references it cannot resolve. op-sa would
		// refuse at run time too, but only after the scope and seat exist.
		ready, reason, bin := opSAStatus()
		if ready != probe.ToolYes {
			res.State = "refused"
			res.Reason = "env has op:// references but op-sa is not ready on this host (" + ready + ": " + reason + ")"
			return res, nil
		}
		s.OpSABin = bin
	}
	res.Slice = s.PlacementSlice()
	argv := launchArgv(s)
	res.Argv = argv
	res.SliceArgv = sliceArgv(s)
	// Cap the slice first: if the cap cannot be set nothing is launched, so a
	// placement never runs uncapped.
	if _, err := r.Run(ctx, res.SliceArgv[0], res.SliceArgv[1:]...); err != nil {
		res.State = "failed"
		res.Reason = "set-property: " + err.Error()
		return res, err
	}
	if _, err := r.Run(ctx, argv[0], argv[1:]...); err != nil {
		res.State = "failed"
		res.Reason = "systemd-run: " + err.Error()
		return res, err
	}
	res.StartedAt = launchNow()

	out, err := r.Run(ctx, "systemctl", "--user", "show", s.Unit(), "-p", "ActiveState,SubState")
	if err != nil {
		// systemd-run succeeded, so the scope may well be running: this is
		// START_UNKNOWN, never "failed". Pids are still looked up.
		res.State = "unknown"
		res.Reason = "systemctl show: " + err.Error()
		res.Pids = panePids(ctx, r, s.TmuxSession())
		return res, err
	}
	var active, sub string
	for _, ln := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(ln), "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			active = v
		case "SubState":
			sub = v
		}
	}
	if active == "active" {
		res.State = "started"
	} else {
		res.State = "failed"
		res.Reason = "scope " + active + "/" + sub
	}

	res.Pids = panePids(ctx, r, s.TmuxSession())
	if res.State == "started" {
		var escaped []CgroupObs
		res.Cgroups, escaped = checkCgroups(ctx, r, res.Slice, res.Pids)
		if len(escaped) > 0 {
			// Running but outside the cap and outside Stop's reach: START_UNKNOWN
			// keeps the seat held and never relaunches; "failed" would free
			// the seat under a live process.
			res.State = "unknown"
			res.Reason = fmt.Sprintf("cgroup-escape: pid %d in %s, want under %s", escaped[0].Pid, escaped[0].Path, res.Slice)
		}
	}
	return res, nil
}

// parseIDSlices reads "Id=..\nSlice=..\n\n" blocks from systemctl show.
func parseIDSlices(out []byte) map[string]string {
	m := map[string]string{}
	for id, p := range parseIDProps(out) {
		m[id] = p.Slice
	}
	return m
}

// unitProps is one unit's block of `systemctl show -p Id,Slice,Result`.
type unitProps struct{ Slice, Result string }

// parseIDProps reads "Id=..\nSlice=..\nResult=..\n\n" blocks from systemctl show.
func parseIDProps(out []byte) map[string]unitProps {
	m := map[string]unitProps{}
	var id, slice, result string
	flush := func() {
		if id != "" {
			m[id] = unitProps{Slice: slice, Result: result}
		}
		id, slice, result = "", "", ""
	}
	for _, ln := range strings.Split(string(out), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			flush()
			continue
		}
		if k, v, ok := strings.Cut(ln, "="); ok {
			switch k {
			case "Id":
				id = v
			case "Slice":
				slice = v
			case "Result":
				result = v
			}
		}
	}
	flush()
	return m
}

// Stop stops a placement by stopping its slice, which takes the tmux server
// scope and every tmux-spawn-*.scope under it down together; stopping only
// the launch scope would leave the panes running. It is the drain and
// preemption primitive and the only way the agent ever ends a process.
func Stop(ctx context.Context, r Runner, s LaunchSpec) error {
	if _, err := r.Run(ctx, "systemctl", "--user", "stop", s.PlacementSlice()); err != nil {
		return fmt.Errorf("systemctl stop %s: %w", s.PlacementSlice(), err)
	}
	return nil
}

// panePids lists the pane pids of the unit's private tmux server; a failure
// (server gone, tmux missing) reads as no pids and changes no state.
func panePids(ctx context.Context, r Runner, session string) []int {
	pout, perr := r.Run(ctx, "tmux", "-L", session, "list-panes", "-a", "-F", "#{pane_pid}")
	if perr != nil {
		return nil
	}
	return parsePids(pout)
}

// ListUnits returns every loaded agent-*/job-* scope with its state. A scope
// carries no exit code, so ExitCode is always nil.
func ListUnits(ctx context.Context, r Runner) ([]UnitState, error) {
	out, err := r.Run(ctx, "systemctl", "--user", "list-units", "--all", "--plain", "--no-legend", "--output=json", "agent-*.scope", "job-*.scope")
	if err != nil {
		return nil, fmt.Errorf("systemctl list-units: %w", err)
	}
	var rows []struct {
		Unit   string `json:"unit"`
		Load   string `json:"load"`
		Active string `json:"active"`
		Sub    string `json:"sub"`
		Desc   string `json:"description"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("systemctl list-units: bad json: %w", err)
	}
	// One show call for every unit's slice: a unit whose slice is not its
	// placement slice was launched by something else and is reported foreign
	// so the controller never reconciles it against a lease.
	// The same call reads Result, which says why a failed scope failed
	// ("timeout" = RuntimeMaxSec, "oom-kill"); it travels on job receipts.
	slices := map[string]unitProps{}
	if len(rows) > 0 {
		args := []string{"--user", "show", "-p", "Id,Slice,Result"}
		for _, row := range rows {
			args = append(args, row.Unit)
		}
		if sout, serr := r.Run(ctx, "systemctl", args...); serr == nil {
			slices = parseIDProps(sout)
		}
	}
	units := make([]UnitState, 0, len(rows))
	for _, row := range rows {
		session := strings.TrimSuffix(row.Unit, ".scope")
		kind, pid, _ := strings.Cut(session, "-")
		u := UnitState{
			Unit:        row.Unit,
			Kind:        kind,
			PlacementID: pid,
			Active:      row.Active == "active",
			SubState:    row.Sub,
		}
		if pr, ok := slices[row.Unit]; ok {
			u.Slice = pr.Slice
			u.Foreign = pr.Slice != LaunchSpec{Kind: kind, PlacementID: pid}.PlacementSlice()
			if !u.Active && u.SubState == "failed" {
				u.Result = pr.Result
			}
		}
		if pout, perr := r.Run(ctx, "tmux", "-L", session, "list-panes", "-a", "-F", "#{pane_pid}"); perr == nil {
			for _, ln := range strings.Split(string(pout), "\n") {
				if strings.TrimSpace(ln) != "" {
					u.Pids++
				}
			}
		}
		units = append(units, u)
	}
	return units, nil
}
