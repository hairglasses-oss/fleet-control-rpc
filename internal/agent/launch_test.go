package agent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// launchCall is one recorded Runner call.
type launchCall struct {
	Name string
	Args []string
}

func (c launchCall) argv() []string { return append([]string{c.Name}, c.Args...) }

// launchScript is one scripted response keyed by the joined argv.
type launchScript struct {
	out string
	err error
}

// launchFakeRunner records argv and answers from a script keyed by the joined
// argv. An unscripted call is an error so a stray command fails the test.
type launchFakeRunner struct {
	calls  []launchCall
	script map[string]launchScript
}

func (f *launchFakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, launchCall{Name: name, Args: append([]string(nil), args...)})
	key := strings.Join(append([]string{name}, args...), " ")
	if s, ok := f.script[key]; ok {
		return []byte(s.out), s.err
	}
	// set-property succeeds unless scripted under the short key.
	if name == "systemctl" && len(args) > 1 && args[1] == "set-property" {
		if s, ok := f.script["set-property"]; ok {
			return []byte(s.out), s.err
		}
		return nil, nil
	}
	// systemd-run is keyed by prefix so tests need not repeat the whole argv.
	if name == "systemd-run" {
		if s, ok := f.script["systemd-run"]; ok {
			return []byte(s.out), s.err
		}
	}
	return nil, errors.New("unscripted call: " + key)
}

func (f *launchFakeRunner) names() []string {
	var n []string
	for _, c := range f.calls {
		n = append(n, c.Name)
	}
	return n
}

func goodSpec() LaunchSpec {
	return LaunchSpec{
		Schema:      SchemaLaunch,
		Kind:        KindAgent,
		PlacementID: "p-0001",
		Cmd:         []string{"claude", "--resume"},
	}
}

func TestLaunchValidate(t *testing.T) {
	credKeys := []struct{ name, val string }{
		{"sk prefix", "sk-" + "abc"},
		{"ghp prefix", "ghp_" + "abc"},
		{"github_pat prefix", "github_pat_" + "abc"},
		{"AKIA prefix", "AKIA" + "ABC"},
		{"xox prefix", "xox" + "b-1"},
		{"BEGIN marker", "x -----BEGIN " + "KEY-----"},
		{"32 run", strings.Repeat("a", 32)},
		{"long base64ish", strings.Repeat("Ab+/", 10)},
	}
	tests := []struct {
		name string
		mut  func(*LaunchSpec)
		want string
	}{
		{"valid", func(s *LaunchSpec) {}, ""},
		{"valid job", func(s *LaunchSpec) { s.Kind = KindJob }, ""},
		{"valid full", func(s *LaunchSpec) {
			s.Cwd = "/data/w"
			s.MemoryMaxBytes = 100
			s.MemoryHighBytes = 100
			s.TasksMax = 1
			s.Env = map[string]string{"_A1": "x", "TOKEN_REF": "op://vault/item/field", "SHORT": strings.Repeat("a", 31)}
		}, ""},
		{"bad schema", func(s *LaunchSpec) { s.Schema = "x" }, "schema must be fleet.launch.v1"},
		{"bad kind", func(s *LaunchSpec) { s.Kind = "svc" }, "kind must be agent or job"},
		{"empty kind", func(s *LaunchSpec) { s.Kind = "" }, "kind must be agent or job"},
		{"placement short", func(s *LaunchSpec) { s.PlacementID = "abc" }, "placement_id must match ^[a-z0-9][a-z0-9-]{3,63}$"},
		{"placement upper", func(s *LaunchSpec) { s.PlacementID = "Abcd" }, "placement_id must match ^[a-z0-9][a-z0-9-]{3,63}$"},
		{"placement leading dash", func(s *LaunchSpec) { s.PlacementID = "-abcd" }, "placement_id must match ^[a-z0-9][a-z0-9-]{3,63}$"},
		{"placement too long", func(s *LaunchSpec) { s.PlacementID = strings.Repeat("a", 65) }, "placement_id must match ^[a-z0-9][a-z0-9-]{3,63}$"},
		{"placement max ok", func(s *LaunchSpec) { s.PlacementID = strings.Repeat("a", 64) }, ""},
		{"cmd empty", func(s *LaunchSpec) { s.Cmd = nil }, "cmd is empty"},
		{"cmd element empty", func(s *LaunchSpec) { s.Cmd = []string{"a", ""} }, "cmd[1] is empty"},
		{"cwd relative", func(s *LaunchSpec) { s.Cwd = "work" }, "cwd must be an absolute path"},
		{"mem max negative", func(s *LaunchSpec) { s.MemoryMaxBytes = -1 }, "memory_max_bytes must not be negative"},
		{"mem high negative", func(s *LaunchSpec) { s.MemoryHighBytes = -1 }, "memory_high_bytes must not be negative"},
		{"high above max", func(s *LaunchSpec) { s.MemoryMaxBytes = 10; s.MemoryHighBytes = 11 }, "memory_high_bytes must not exceed memory_max_bytes"},
		{"high without max ok", func(s *LaunchSpec) { s.MemoryHighBytes = 11 }, ""},
		{"tasks negative", func(s *LaunchSpec) { s.TasksMax = -1 }, "tasks_max must not be negative"},
		{"env key lower", func(s *LaunchSpec) { s.Env = map[string]string{"foo": "x"} }, `env key "foo" must match ^[A-Z_][A-Z0-9_]*$`},
		{"env key digit first", func(s *LaunchSpec) { s.Env = map[string]string{"1A": "x"} }, `env key "1A" must match ^[A-Z_][A-Z0-9_]*$`},
		{"env key empty", func(s *LaunchSpec) { s.Env = map[string]string{"": "x"} }, `env key "" must match ^[A-Z_][A-Z0-9_]*$`},
		{"order: schema before kind", func(s *LaunchSpec) { s.Schema = "x"; s.Kind = "y" }, "schema must be fleet.launch.v1"},
		{"order: cmd before cwd", func(s *LaunchSpec) { s.Cmd = nil; s.Cwd = "rel" }, "cmd is empty"},
		{"order: key before value", func(s *LaunchSpec) {
			s.Env = map[string]string{"A": "sk-" + "abc", "b": "x"}
		}, `env key "b" must match ^[A-Z_][A-Z0-9_]*$`},
	}
	for _, c := range credKeys {
		c := c
		tests = append(tests, struct {
			name string
			mut  func(*LaunchSpec)
			want string
		}{"credential " + c.name, func(s *LaunchSpec) { s.Env = map[string]string{"TOK": c.val} }, "env TOK value looks like a credential; pass an op:// reference"})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := goodSpec()
			tc.mut(&s)
			if got := Validate(s); got != tc.want {
				t.Fatalf("Validate = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLaunchValidateNeverEchoesValue(t *testing.T) {
	s := goodSpec()
	secret := "ghp_" + strings.Repeat("z", 40)
	s.Env = map[string]string{"TOK": secret}
	if got := Validate(s); got == "" || strings.Contains(got, secret) {
		t.Fatalf("reason %q must be non-empty and not echo the value", got)
	}
}

func TestLaunchRefusedRunsNothing(t *testing.T) {
	f := &launchFakeRunner{}
	s := goodSpec()
	s.Cmd = nil
	res, err := Launch(context.Background(), f, s)
	if err != nil {
		t.Fatalf("refusal must be a nil error, got %v", err)
	}
	want := LaunchResult{Schema: SchemaLaunch, Unit: "agent-p-0001.scope", State: "refused", Reason: "cmd is empty"}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("res = %+v, want %+v", res, want)
	}
	if len(f.calls) != 0 {
		t.Fatalf("refused spec ran %v", f.names())
	}
}

const (
	showActive = "ActiveState=active\nSubState=running\n"
	panesCall  = "tmux -L agent-p-0001 list-panes -a -F #{pane_pid}"
	showCall   = "systemctl --user show agent-p-0001.scope -p ActiveState,SubState"
)

func TestLaunchArgvAndStates(t *testing.T) {
	fixed := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	old := launchNow
	launchNow = func() time.Time { return fixed }
	defer func() { launchNow = old }()
	stubOpSA(t, "yes", "", "/opt/fleet-example/bin/op-sa")

	agentDefaultArgv := []string{
		"systemd-run", "--user", "--scope", "--unit=agent-p-0001.scope", "--slice=agent-agent_p_0001.slice",
		"-p", "MemoryMax=12884901888", "-p", "MemoryHigh=10737418240", "-p", "TasksMax=4096",
		"-p", "RuntimeMaxSec=45000", "-p", "TimeoutStopSec=60", "-p", "ManagedOOMPreference=avoid",
		"--", "env",
		"tmux", "-f", "/dev/null", "-L", "agent-p-0001", "new-session", "-d", "-s", "agent-p-0001", `'claude' '--settings' '{"crossSessionInbound":"accept"}' '--resume'`,
	}
	jobArgv := []string{
		"systemd-run", "--user", "--scope", "--unit=job-build-7.scope", "--slice=jobs-job_build_7.slice",
		"-p", "MemoryMax=2000", "-p", "MemoryHigh=1000", "-p", "TasksMax=64",
		"-p", "RuntimeMaxSec=45000", "-p", "TimeoutStopSec=60",
		"-p", "CPUWeight=50", "-p", "IOWeight=50",
		"--working-directory=/data/w",
		"--", "env", "A=1", "B=op://v/i/f", "OP_SA_NAME=fleet-agents-ro",
		"tmux", "-f", "/dev/null", "-L", "job-build-7", "new-session", "-d", "-s", "job-build-7", `'fleet-host-agent' 'job-exec' '--placement-id' 'build-7' '--' '/opt/fleet-example/bin/op-sa' 'run' '--' 'env' '-u' 'OP_SERVICE_ACCOUNT_TOKEN' 'sh' '-c' 'echo '\''hi'\'' && make'`,
	}
	jobArgvStateDir := []string{
		"systemd-run", "--user", "--scope", "--unit=job-build-8.scope", "--slice=jobs-job_build_8.slice",
		"-p", "MemoryMax=2000", "-p", "MemoryHigh=1000", "-p", "TasksMax=64",
		"-p", "RuntimeMaxSec=45000", "-p", "TimeoutStopSec=60",
		"-p", "CPUWeight=50", "-p", "IOWeight=50",
		"--", "env",
		"tmux", "-f", "/dev/null", "-L", "job-build-8", "new-session", "-d", "-s", "job-build-8", `'fleet-host-agent' 'job-exec' '--placement-id' 'build-8' '--state-dir' '/custom/state' '--' 'true'`,
	}

	tests := []struct {
		name      string
		spec      LaunchSpec
		script    map[string]launchScript
		wantArgv  []string
		wantState string
		wantRsn   string
		wantPids  []int
		wantErr   string
		wantCalls []string
	}{
		{
			name:      "agent defaults started with pids",
			spec:      goodSpec(),
			script:    map[string]launchScript{"systemd-run": {}, showCall: {out: showActive}, panesCall: {out: "101\n102\n"}},
			wantArgv:  agentDefaultArgv,
			wantState: "started",
			wantPids:  []int{101, 102},
			wantCalls: []string{"systemctl", "systemd-run", "systemctl", "tmux", "cat", "cat"},
		},
		{
			name: "job with all options, sorted env, quoting",
			spec: LaunchSpec{
				Schema: SchemaLaunch, Kind: KindJob, PlacementID: "build-7",
				Cmd: []string{"sh", "-c", "echo 'hi' && make"}, Cwd: "/data/w",
				Env:            map[string]string{"B": "op://v/i/f", "A": "1"},
				MemoryMaxBytes: 2000, MemoryHighBytes: 1000, TasksMax: 64, Slice: "jobs.slice",
			},
			script: map[string]launchScript{
				"systemd-run": {},
				"systemctl --user show job-build-7.scope -p ActiveState,SubState": {out: showActive},
				"tmux -L job-build-7 list-panes -a -F #{pane_pid}":                {out: "7\n"},
			},
			wantArgv:  jobArgv,
			wantState: "started",
			wantPids:  []int{7},
			wantCalls: []string{"systemctl", "systemd-run", "systemctl", "tmux", "cat"},
		},
		{
			name: "job with state-dir",
			spec: LaunchSpec{
				Schema: SchemaLaunch, Kind: KindJob, PlacementID: "build-8",
				Cmd:            []string{"true"},
				MemoryMaxBytes: 2000, MemoryHighBytes: 1000, TasksMax: 64, Slice: "jobs.slice",
				StateDir: "/custom/state",
			},
			script: map[string]launchScript{
				"systemd-run": {},
				"systemctl --user show job-build-8.scope -p ActiveState,SubState": {out: showActive},
				"tmux -L job-build-8 list-panes -a -F #{pane_pid}":                {out: "8\n"},
			},
			wantArgv:  jobArgvStateDir,
			wantState: "started",
			wantPids:  []int{8},
			wantCalls: []string{"systemctl", "systemd-run", "systemctl", "tmux", "cat"},
		},
		{
			name:      "pids lookup fails leaves state and pids",
			spec:      goodSpec(),
			script:    map[string]launchScript{"systemd-run": {}, showCall: {out: showActive}, panesCall: {err: errors.New("no server")}},
			wantArgv:  agentDefaultArgv,
			wantState: "started",
			wantCalls: []string{"systemctl", "systemd-run", "systemctl", "tmux"},
		},
		{
			name:      "pid lines skip junk",
			spec:      goodSpec(),
			script:    map[string]launchScript{"systemd-run": {}, showCall: {out: showActive}, panesCall: {out: "5\nx\n\n6"}},
			wantArgv:  agentDefaultArgv,
			wantState: "started",
			wantPids:  []int{5, 6},
			wantCalls: []string{"systemctl", "systemd-run", "systemctl", "tmux", "cat", "cat"},
		},
		{
			name:      "scope exited at once",
			spec:      goodSpec(),
			script:    map[string]launchScript{"systemd-run": {}, showCall: {out: "ActiveState=inactive\nSubState=dead\n"}, panesCall: {err: errors.New("no server")}},
			wantArgv:  agentDefaultArgv,
			wantState: "failed",
			wantRsn:   "scope inactive/dead",
			wantCalls: []string{"systemctl", "systemd-run", "systemctl", "tmux"},
		},
		{
			name:      "systemd-run fails",
			spec:      goodSpec(),
			script:    map[string]launchScript{"systemd-run": {err: errors.New("exit 1")}},
			wantArgv:  agentDefaultArgv,
			wantState: "failed",
			wantRsn:   "systemd-run: exit 1",
			wantErr:   "exit 1",
			wantCalls: []string{"systemctl", "systemd-run"},
		},
		{
			name:      "systemctl show fails",
			spec:      goodSpec(),
			script:    map[string]launchScript{"systemd-run": {}, showCall: {err: errors.New("bus down")}},
			wantArgv:  agentDefaultArgv,
			wantState: "unknown", // Systemd-run succeeded, scope state unreadable
			wantRsn:   "systemctl show: bus down",
			wantErr:   "bus down",
			wantCalls: []string{"systemctl", "systemd-run", "systemctl", "tmux"}, // pids still read on unknown
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &launchFakeRunner{script: tc.script}
			res, err := Launch(context.Background(), f, tc.spec)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error %v", err)
			}
			if tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if res.Schema != SchemaLaunch || res.Unit != tc.spec.Unit() {
				t.Fatalf("schema/unit = %q/%q", res.Schema, res.Unit)
			}
			if res.State != tc.wantState || res.Reason != tc.wantRsn {
				t.Fatalf("state/reason = %q/%q, want %q/%q", res.State, res.Reason, tc.wantState, tc.wantRsn)
			}
			if !reflect.DeepEqual(res.Argv, tc.wantArgv) {
				t.Fatalf("result argv = %q\nwant %q", res.Argv, tc.wantArgv)
			}
			if len(f.calls) < 2 || !reflect.DeepEqual(f.calls[1].argv(), tc.wantArgv) {
				t.Fatalf("ran argv = %q\nwant %q", f.calls[len(f.calls)-1].argv(), tc.wantArgv)
			}
			wantSlice := append([]string{"systemctl", "--user", "set-property", "--runtime", tc.spec.PlacementSlice()}, resourceProps(tc.spec)...)
			if !reflect.DeepEqual(f.calls[0].argv(), wantSlice) || !reflect.DeepEqual(res.SliceArgv, wantSlice) || res.Slice != tc.spec.PlacementSlice() {
				t.Fatalf("slice argv = %q / %q slice=%q, want %q", f.calls[0].argv(), res.SliceArgv, res.Slice, wantSlice)
			}
			if !reflect.DeepEqual(f.names(), tc.wantCalls) {
				t.Fatalf("calls = %v, want %v", f.names(), tc.wantCalls)
			}
			if !reflect.DeepEqual(res.Pids, tc.wantPids) {
				t.Fatalf("pids = %v, want %v", res.Pids, tc.wantPids)
			}
			if tc.wantErr == "systemd-run" || tc.wantRsn == "systemd-run: exit 1" {
				if !res.StartedAt.IsZero() {
					t.Fatalf("StartedAt set on a failed systemd-run")
				}
			} else if !res.StartedAt.Equal(fixed) {
				t.Fatalf("StartedAt = %v, want %v", res.StartedAt, fixed)
			}
		})
	}
}

func TestLaunchListUnits(t *testing.T) {
	listCall := "systemctl --user list-units --all --plain --no-legend --output=json agent-*.scope job-*.scope"
	tests := []struct {
		name    string
		script  map[string]launchScript
		want    []UnitState
		wantErr string
	}{
		{
			name: "two units, one pane lookup fails",
			script: map[string]launchScript{
				listCall: {out: `[{"unit":"agent-p-0001.scope","load":"loaded","active":"active","sub":"running","description":"d"},` +
					`{"unit":"job-build-7.scope","load":"loaded","active":"failed","sub":"failed","description":"d"}]`},
				"systemctl --user show -p Id,Slice,Result agent-p-0001.scope job-build-7.scope": {out: "Id=agent-p-0001.scope\nSlice=agent-agent_p_0001.slice\n\nId=job-build-7.scope\nSlice=agent.slice\n"},
				"tmux -L agent-p-0001 list-panes -a -F #{pane_pid}":                             {out: "1\n2\n3\n"},
				"tmux -L job-build-7 list-panes -a -F #{pane_pid}":                              {err: errors.New("no server")},
			},
			want: []UnitState{
				{Unit: "agent-p-0001.scope", Kind: "agent", PlacementID: "p-0001", Active: true, SubState: "running", Pids: 3, Slice: "agent-agent_p_0001.slice"},
				{Unit: "job-build-7.scope", Kind: "job", PlacementID: "build-7", Active: false, SubState: "failed", Pids: 0, Slice: "agent.slice", Foreign: true},
			},
		},
		{
			// A job scope stopped at RuntimeMaxSec stays loaded failed with
			// Result=timeout; the Result of an active unit is never reported.
			name: "own failed job scope carries its systemd Result",
			script: map[string]launchScript{
				listCall: {out: `[{"unit":"job-build-8.scope","load":"loaded","active":"failed","sub":"failed","description":"d"},` +
					`{"unit":"job-build-9.scope","load":"loaded","active":"active","sub":"running","description":"d"}]`},
				"systemctl --user show -p Id,Slice,Result job-build-8.scope job-build-9.scope": {out: "Id=job-build-8.scope\nSlice=agent-job_build_8.slice\nResult=timeout\n\nId=job-build-9.scope\nSlice=agent-job_build_9.slice\nResult=success\n"},
				"tmux -L job-build-8 list-panes -a -F #{pane_pid}":                             {err: errors.New("no server")},
				"tmux -L job-build-9 list-panes -a -F #{pane_pid}":                             {out: "7\n"},
			},
			want: []UnitState{
				{Unit: "job-build-8.scope", Kind: "job", PlacementID: "build-8", SubState: "failed", Slice: "agent-job_build_8.slice", Result: "timeout"},
				{Unit: "job-build-9.scope", Kind: "job", PlacementID: "build-9", Active: true, SubState: "running", Pids: 1, Slice: "agent-job_build_9.slice"},
			},
		},
		{
			name:   "empty array is empty non-nil",
			script: map[string]launchScript{listCall: {out: "[]"}},
			want:   []UnitState{},
		},
		{
			name:    "list-units fails",
			script:  map[string]launchScript{listCall: {err: errors.New("bus down")}},
			wantErr: "systemctl list-units: bus down",
		},
		{
			name:    "bad json",
			script:  map[string]launchScript{listCall: {out: "not json"}},
			wantErr: "systemctl list-units: bad json: ",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &launchFakeRunner{script: tc.script}
			got, err := ListUnits(context.Background(), f)
			if tc.wantErr != "" {
				if err == nil || !strings.HasPrefix(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want prefix %q", err, tc.wantErr)
				}
				if got != nil {
					t.Fatalf("got %v on error, want nil", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error %v", err)
			}
			if got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
			for _, u := range got {
				if u.ExitCode != nil {
					t.Fatalf("ExitCode must stay nil, got %v", *u.ExitCode)
				}
			}
			if !reflect.DeepEqual(f.calls[0].argv(), strings.Fields(listCall)) {
				t.Fatalf("first call = %q", f.calls[0].argv())
			}
		})
	}
}

// TestLaunchSetPropertyFails: the cap could not be set, so nothing launched;
// the systemd-run argv is still reported for the evidence log.
func TestLaunchSetPropertyFails(t *testing.T) {
	f := &launchFakeRunner{script: map[string]launchScript{"set-property": {err: errors.New("no bus")}}}
	res, err := Launch(context.Background(), f, goodSpec())
	if err == nil || res.State != "failed" || res.Reason != "set-property: no bus" {
		t.Fatalf("got %+v err=%v", res, err)
	}
	if !reflect.DeepEqual(f.names(), []string{"systemctl"}) || len(res.Argv) == 0 || res.Argv[0] != "systemd-run" {
		t.Fatalf("calls %v argv %v", f.names(), res.Argv)
	}
}

// TestStopStopsTheSlice pins the stop primitive: the slice, never the scope.
func TestStopStopsTheSlice(t *testing.T) {
	f := &launchFakeRunner{script: map[string]launchScript{"systemctl --user stop agent-agent_p_0001.slice": {}}}
	if err := Stop(context.Background(), f, goodSpec()); err != nil {
		t.Fatal(err)
	}
	f = &launchFakeRunner{script: map[string]launchScript{"systemctl --user stop agent-agent_p_0001.slice": {err: errors.New("exit 1")}}}
	if err := Stop(context.Background(), f, goodSpec()); err == nil || !strings.Contains(err.Error(), "agent-agent_p_0001.slice") {
		t.Fatalf("err %v", err)
	}
}

// TestPlacementSlice pins the name: parent prefix, kind, dashes to underscores.
func TestPlacementSlice(t *testing.T) {
	s := goodSpec()
	if got := s.PlacementSlice(); got != "agent-agent_p_0001.slice" {
		t.Fatalf("%q", got)
	}
	s.Kind, s.PlacementID, s.Slice = KindJob, "ci-0001", "jobs.slice"
	if got := s.PlacementSlice(); got != "jobs-job_ci_0001.slice" {
		t.Fatalf("%q", got)
	}
}

// TestListUnitsSliceUnreadable: when the slice lookup fails the units are
// still listed, with no slice and not flagged foreign (unknown is not "ours").
func TestListUnitsSliceUnreadable(t *testing.T) {
	listCall := "systemctl --user list-units --all --plain --no-legend --output=json agent-*.scope job-*.scope"
	f := &launchFakeRunner{script: map[string]launchScript{
		listCall: {out: `[{"unit":"agent-p-0001.scope","load":"loaded","active":"active","sub":"running","description":"d"}]`},
		"systemctl --user show -p Id,Slice,Result agent-p-0001.scope": {err: errors.New("bus down")},
		"tmux -L agent-p-0001 list-panes -a -F #{pane_pid}":           {out: "1\n"},
	}}
	got, err := ListUnits(context.Background(), f)
	if err != nil || len(got) != 1 || got[0].Slice != "" || got[0].Foreign || got[0].Pids != 1 {
		t.Fatalf("got %+v err=%v", got, err)
	}
}

func TestLaunchHgSecretWrap(t *testing.T) {
	fixed := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	old := launchNow
	launchNow = func() time.Time { return fixed }
	defer func() { launchNow = old }()
	stubOpSA(t, "yes", "", "/var/lib/fleet/.local/bin/hg-secret")

	agentSpec := LaunchSpec{
		Schema:      SchemaLaunch,
		Kind:        KindAgent,
		PlacementID: "p-0002",
		Cmd:         []string{"claude", "--resume"},
		Env: map[string]string{
			"Z_TOKEN": "op://v/i/z",
			"A_PLAIN": "1",
			"B_TOKEN": "op://v/i/b",
		},
	}
	if got := agentSpec.SecretEnvKeys(); !reflect.DeepEqual(got, []string{"B_TOKEN", "Z_TOKEN"}) {
		t.Fatalf("SecretEnvKeys = %v, want [B_TOKEN Z_TOKEN]", got)
	}
	wantAgentArgv := []string{
		"systemd-run", "--user", "--scope", "--unit=agent-p-0002.scope", "--slice=agent-agent_p_0002.slice",
		"-p", "MemoryMax=12884901888", "-p", "MemoryHigh=10737418240", "-p", "TasksMax=4096",
		"-p", "RuntimeMaxSec=45000", "-p", "TimeoutStopSec=60", "-p", "ManagedOOMPreference=avoid",
		"--", "env", "A_PLAIN=1",
		"tmux", "-f", "/dev/null", "-L", "agent-p-0002", "new-session", "-d", "-s", "agent-p-0002",
		`'/var/lib/fleet/.local/bin/hg-secret' '--run' 'B_TOKEN,Z_TOKEN' '--' 'claude' '--settings' '{"crossSessionInbound":"accept"}' '--resume'`,
	}
	f := &launchFakeRunner{script: map[string]launchScript{
		"systemd-run": {},
		"systemctl --user show agent-p-0002.scope -p ActiveState,SubState": {out: showActive},
		"tmux -L agent-p-0002 list-panes -a -F #{pane_pid}":                {out: "11\n"},
	}}
	res, err := Launch(context.Background(), f, agentSpec)
	if err != nil || res.State != "started" {
		t.Fatalf("agent launch = %+v err=%v", res, err)
	}
	if !reflect.DeepEqual(res.Argv, wantAgentArgv) {
		t.Fatalf("agent argv = %q\nwant %q", res.Argv, wantAgentArgv)
	}

	jobSpec := LaunchSpec{
		Schema:      SchemaLaunch,
		Kind:        KindJob,
		PlacementID: "build-9",
		Cmd:         []string{"sh", "-c", "make"},
		Cwd:         "/data/w",
		Env: map[string]string{
			"Z_TOKEN": "op://v/i/z",
			"A_PLAIN": "1",
			"B_TOKEN": "op://v/i/b",
		},
		MemoryMaxBytes: 2000, MemoryHighBytes: 1000, TasksMax: 64, Slice: "jobs.slice",
	}
	wantJobArgv := []string{
		"systemd-run", "--user", "--scope", "--unit=job-build-9.scope", "--slice=jobs-job_build_9.slice",
		"-p", "MemoryMax=2000", "-p", "MemoryHigh=1000", "-p", "TasksMax=64",
		"-p", "RuntimeMaxSec=45000", "-p", "TimeoutStopSec=60",
		"-p", "CPUWeight=50", "-p", "IOWeight=50",
		"--working-directory=/data/w",
		"--", "env", "A_PLAIN=1",
		"tmux", "-f", "/dev/null", "-L", "job-build-9", "new-session", "-d", "-s", "job-build-9",
		`'fleet-host-agent' 'job-exec' '--placement-id' 'build-9' '--' '/var/lib/fleet/.local/bin/hg-secret' '--run' 'B_TOKEN,Z_TOKEN' '--' 'sh' '-c' 'make'`,
	}
	fj := &launchFakeRunner{script: map[string]launchScript{
		"systemd-run": {},
		"systemctl --user show job-build-9.scope -p ActiveState,SubState": {out: showActive},
		"tmux -L job-build-9 list-panes -a -F #{pane_pid}":                {out: "12\n"},
	}}
	resJ, err := Launch(context.Background(), fj, jobSpec)
	if err != nil || resJ.State != "started" {
		t.Fatalf("job launch = %+v err=%v", resJ, err)
	}
	if !reflect.DeepEqual(resJ.Argv, wantJobArgv) {
		t.Fatalf("job argv = %q\nwant %q", resJ.Argv, wantJobArgv)
	}
}
