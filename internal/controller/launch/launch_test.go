package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type call struct {
	stdin []byte
	name  string
	args  []string
}

type fakeRunner struct {
	calls []call
	out   []byte
	err   error
}

func (f *fakeRunner) RunInput(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, call{stdin: stdin, name: name, args: args})
	return f.out, f.err
}

var (
	host = model.Host{Hid: "node-9", SSHAlias: "studio-host-9"}
	spec = agent.LaunchSpec{
		Schema:      "fleet.launch.v1",
		Kind:        agent.KindJob,
		PlacementID: "p-0001",
		Cmd:         []string{"echo", "hi"},
		Env:         map[string]string{"REF_A": "plain-a"},
	}
	defOpts = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}
)

func wantArgv(opts []string, tail ...string) []string {
	w := []string{"ssh"}
	w = append(w, opts...)
	w = append(w, "studio-host-9", "--", "env", "PATH=$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin", "FCP_MULTIHOST=1", "fleet-host-agent")
	return append(w, tail...)
}

func reply(t *testing.T, r agent.LaunchResult) []byte {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func gotArgv(c call) []string { return append([]string{c.name}, c.args...) }

func TestArgv(t *testing.T) {
	if got, want := Argv(host, false), wantArgv(defOpts, "launch"); !reflect.DeepEqual(got, want) {
		t.Errorf("Argv = %v, want %v", got, want)
	}
	if got, want := Argv(host, true), wantArgv(defOpts, "launch", "--dry-run"); !reflect.DeepEqual(got, want) {
		t.Errorf("Argv dry = %v, want %v", got, want)
	}
}

func TestLaunchArgvAndStdin(t *testing.T) {
	started := agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: spec.Unit(), State: "started"}
	wantStdin, _ := json.Marshal(spec)
	for _, tc := range []struct {
		name string
		dry  bool
		want []string
	}{
		{"launch", false, wantArgv(defOpts, "launch")},
		{"dry-run", true, wantArgv(defOpts, "launch", "--dry-run")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{out: reply(t, started)}
			l := &SSH{Runner: f}
			var res agent.LaunchResult
			var err error
			if tc.dry {
				res, err = l.LaunchDryRun(context.Background(), host, spec)
			} else {
				res, err = l.Launch(context.Background(), host, spec)
			}
			if err != nil || res.State != "started" {
				t.Fatalf("res = %+v err = %v", res, err)
			}
			if len(f.calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(f.calls))
			}
			if got := gotArgv(f.calls[0]); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("argv = %v, want %v", got, tc.want)
			}
			if !bytes.Equal(f.calls[0].stdin, wantStdin) {
				t.Errorf("stdin = %s, want %s", f.calls[0].stdin, wantStdin)
			}
		})
	}
}

func TestCustomSSHOptions(t *testing.T) {
	f := &fakeRunner{out: reply(t, agent.LaunchResult{Schema: agent.SchemaLaunch, State: "started"})}
	l := &SSH{Runner: f, SSHOptions: []string{"-o", "ConnectTimeout=3"}}
	if _, err := l.Launch(context.Background(), host, spec); err != nil {
		t.Fatal(err)
	}
	if got, want := gotArgv(f.calls[0]), wantArgv([]string{"-o", "ConnectTimeout=3"}, "launch"); !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %v, want %v", got, want)
	}
}

func TestReplyMapping(t *testing.T) {
	exitErr := &exec.ExitError{}
	refused := agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: spec.Unit(), State: "refused", Reason: "bad env"}
	wrong := agent.LaunchResult{Schema: "fleet.other.v1", Unit: "x", State: "started"}
	tests := []struct {
		name      string
		out       []byte
		err       error
		wantState string
		wantErr   bool
		reasonHas string
	}{
		{"parsed nil err", reply(t, agent.LaunchResult{Schema: agent.SchemaLaunch, Unit: spec.Unit(), State: "started"}), nil, "started", false, ""},
		{"parsed with exit err", reply(t, refused), exitErr, "refused", false, "bad env"},
		{"empty stdout with err", nil, errors.New("ssh: connect refused"), "unknown", true, "transport: ssh: connect refused"},
		{"garbage stdout", []byte("not json"), nil, "unknown", true, "unparseable reply"},
		{"garbage stdout with err", []byte("<html>"), exitErr, "unknown", true, "unparseable reply"},
		{"wrong schema", reply(t, wrong), nil, "unknown", true, "unparseable reply"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{out: tc.out, err: tc.err}
			res, err := (&SSH{Runner: f}).Launch(context.Background(), host, spec)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if res.State != tc.wantState {
				t.Errorf("State = %q, want %q", res.State, tc.wantState)
			}
			if res.Schema != agent.SchemaLaunch {
				t.Errorf("Schema = %q", res.Schema)
			}
			if !strings.Contains(res.Reason, tc.reasonHas) {
				t.Errorf("Reason = %q, want containing %q", res.Reason, tc.reasonHas)
			}
			if tc.wantErr && res.Unit != spec.Unit() {
				t.Errorf("Unit = %q, want %q", res.Unit, spec.Unit())
			}
		})
	}
}

func TestEmptyAliasRefusesBeforeExec(t *testing.T) {
	f := &fakeRunner{}
	l := &SSH{Runner: f}
	h := model.Host{Hid: "node-9"}
	for _, dry := range []bool{false, true} {
		var res agent.LaunchResult
		var err error
		if dry {
			res, err = l.LaunchDryRun(context.Background(), h, spec)
		} else {
			res, err = l.Launch(context.Background(), h, spec)
		}
		if err == nil || res.State != "refused" || res.Reason != "host node-9 has no ssh alias" || res.Unit != spec.Unit() || res.Schema != agent.SchemaLaunch {
			t.Errorf("dry=%v res = %+v err = %v", dry, res, err)
		}
	}
	if err := l.Stop(context.Background(), h, "job", "p-0001"); err == nil {
		t.Error("Stop with empty alias: want error")
	}
	if len(f.calls) != 0 {
		t.Fatalf("runner called %d times, want 0", len(f.calls))
	}
}

func TestStop(t *testing.T) {
	f := &fakeRunner{}
	if err := (&SSH{Runner: f}).Stop(context.Background(), host, "agent", "p-0001"); err != nil {
		t.Fatal(err)
	}
	want := wantArgv(defOpts, "stop", "--kind", "agent", "--placement-id", "p-0001")
	if len(f.calls) != 1 || !reflect.DeepEqual(gotArgv(f.calls[0]), want) {
		t.Fatalf("calls = %+v, want argv %v", f.calls, want)
	}
}

func TestStopRunnerError(t *testing.T) {
	f := &fakeRunner{err: errors.New("boom")}
	if err := (&SSH{Runner: f}).Stop(context.Background(), host, "job", "p-0001"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want containing boom", err)
	}
}

func TestStopRefusesBadInput(t *testing.T) {
	for _, tc := range []struct{ name, kind, id string }{
		{"bad kind", "service", "p-0001"},
		{"empty kind", "", "p-0001"},
		{"empty id", "agent", ""},
		{"short id", "agent", "p-1"},
		{"upper id", "agent", "P-0001"},
		{"leading dash", "agent", "-p-0001"},
		{"shell meta", "agent", "p-0001;rm"},
		{"too long", "agent", strings.Repeat("a", 65)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{}
			if err := (&SSH{Runner: f}).Stop(context.Background(), host, tc.kind, tc.id); err == nil {
				t.Fatal("want error")
			}
			if len(f.calls) != 0 {
				t.Fatalf("runner called %d times, want 0", len(f.calls))
			}
		})
	}
}

// TestExecInputRunner exercises the real runner on harmless local commands
// (cat and a failing sh), never ssh.
func TestExecInputRunner(t *testing.T) {
	r := ExecInputRunner{}
	out, err := r.RunInput(context.Background(), []byte("hello"), "cat")
	if err != nil || string(out) != "hello" {
		t.Fatalf("cat: out = %q err = %v", out, err)
	}
	out, err = r.RunInput(context.Background(), nil, "sh", "-c", "echo partial; echo oops >&2; exit 3")
	if string(out) != "partial\n" {
		t.Errorf("out = %q, want partial", out)
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want *exec.ExitError", err)
	}
	if !strings.Contains(err.Error(), "oops") {
		t.Errorf("err = %q, want stderr text", err)
	}
	_, err = r.RunInput(context.Background(), nil, "sh", "-c", "head -c 1000 /dev/zero | tr '\\0' x >&2; exit 1")
	if err == nil || len(err.Error()) > 400+200 {
		t.Errorf("stderr not capped: len = %d", len(err.Error()))
	}
}

// the launcher refuses an excluded host before running anything, so a
// caller that skipped placement still cannot start work there.
func TestExcludedHostRefusedBeforeExec(t *testing.T) {
	f := &fakeRunner{}
	l := &SSH{Runner: f}
	for _, h := range []model.Host{{Hid: "home-pc", SSHAlias: "home-pc"}, {Hid: "x", SSHAlias: "laptop-2"}, {Hid: "laptop-1", SSHAlias: "laptop-1"}} {
		for _, dry := range []bool{false, true} {
			var res agent.LaunchResult
			var err error
			if dry {
				res, err = l.LaunchDryRun(context.Background(), h, spec)
			} else {
				res, err = l.Launch(context.Background(), h, spec)
			}
			if err == nil || res.State != "refused" || !strings.Contains(res.Reason, "excluded: ") {
				t.Errorf("%+v dry=%v: res=%+v err=%v; want refused excluded", h, dry, res, err)
			}
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("runner called %d times, want 0", len(f.calls))
	}
	// Control: an ordinary host still reaches the runner.
	f.out = reply(t, agent.LaunchResult{Schema: agent.SchemaLaunch, State: "launched", Unit: spec.Unit()})
	if _, err := l.Launch(context.Background(), host, spec); err != nil || len(f.calls) != 1 {
		t.Fatalf("control node-9: err=%v calls=%d", err, len(f.calls))
	}
}
