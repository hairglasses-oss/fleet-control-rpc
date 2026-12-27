package agent

// A placement's op:// references are resolved by `op-sa run` at scope
// start, the child never gets the service-account token, and nothing launches
// on a host whose op-sa route is not ready.

import (
	"context"
	"strings"
	"testing"
)

// stubOpSA replaces the launch preflight for one test and counts its calls.
func stubOpSA(t *testing.T, ready, reason, bin string) *int {
	t.Helper()
	old := opSAStatus
	n := new(int)
	opSAStatus = func() (string, string, string) { *n++; return ready, reason, bin }
	t.Cleanup(func() { opSAStatus = old })
	return n
}

func secretSpec(kind string, env map[string]string) LaunchSpec {
	return LaunchSpec{Schema: SchemaLaunch, Kind: kind, PlacementID: "p-0043", Cmd: []string{"claude", "--resume"}, Env: env}
}

// tmuxCommand is the shell string tmux new-session runs: the last argv word.
func tmuxCommand(argv []string) string { return argv[len(argv)-1] }

func TestValidateRefusesOPKeys(t *testing.T) {
	for _, k := range []string{"OP_SA_NAME", "OP_SA_TOKEN_FILE", "OP_SERVICE_ACCOUNT_TOKEN", "OP_CONNECT_HOST", "OP_RUN_NO_MASKING", "OP_"} {
		s := secretSpec(KindAgent, map[string]string{k: "fleet-agents-rw"})
		got := Validate(s)
		if !strings.Contains(got, "reserved") || !strings.Contains(got, k) {
			t.Errorf("%s: want a reserved refusal naming the key, got %q", k, got)
		}
		if strings.Contains(got, "fleet-agents-rw") {
			t.Errorf("%s: refusal echoes the value: %q", k, got)
		}
	}
	for _, k := range []string{"OPEN_FILES", "XOP_SA_NAME", "OP"} {
		if got := Validate(secretSpec(KindAgent, map[string]string{k: "1"})); got != "" {
			t.Errorf("%s must be allowed, got %q", k, got)
		}
	}
}

func TestHasSecretRefs(t *testing.T) {
	cases := []struct {
		env  map[string]string
		want bool
	}{
		{nil, false},
		{map[string]string{"A": "1", "B": "op:/v/i/f"}, false},
		{map[string]string{"A": "1", "TOKEN_REF": "op://v/i/f"}, true},
		{map[string]string{"TOKEN_REF": "op://Fleet Agents/garage node-1/access key"}, true},
		{map[string]string{"TOKEN_REF": "op://v/i"}, true}, // malformed: op run fails closed on it
	}
	for _, c := range cases {
		if got := secretSpec(KindAgent, c.env).HasSecretRefs(); got != c.want {
			t.Errorf("%v: HasSecretRefs=%v want %v", c.env, got, c.want)
		}
	}
}

func TestSecretWrapAgentKeepsTerminalAndDropsToken(t *testing.T) {
	calls := stubOpSA(t, "yes", "", "/opt/fleet-example/bin/op-sa")
	f := &FakeRunner{}
	res, err := Launch(context.Background(), f, secretSpec(KindAgent, map[string]string{"TOKEN_REF": "op://v/i/f"}))
	if err != nil || res.State == "refused" {
		t.Fatalf("launch: %+v %v", res, err)
	}
	if *calls != 1 {
		t.Fatalf("preflight calls %d, want 1", *calls)
	}
	want := `'/opt/fleet-example/bin/op-sa' 'run' '--no-masking' '--' 'env' '-u' 'OP_SERVICE_ACCOUNT_TOKEN' 'claude' '--settings' '{"crossSessionInbound":"accept"}' '--resume'`
	if got := tmuxCommand(res.Argv); got != want {
		t.Fatalf("tmux command\n got %s\nwant %s", got, want)
	}
	envAt := -1
	for i, w := range res.Argv {
		if w == "env" {
			envAt = i
			break
		}
	}
	if envAt < 0 || res.Argv[envAt+1] != "TOKEN_REF=op://v/i/f" || res.Argv[envAt+2] != "OP_SA_NAME="+"fleet-agents-ro" {
		t.Fatalf("env words: %q", res.Argv)
	}
}

func TestNoWrapWithoutReferences(t *testing.T) {
	calls := stubOpSA(t, "no", "no-token", "")
	f := &FakeRunner{}
	res, err := Launch(context.Background(), f, secretSpec(KindAgent, map[string]string{"A": "plain"}))
	if err != nil || res.State == "refused" {
		t.Fatalf("a spec without references must launch whatever op-sa's state: %+v %v", res, err)
	}
	if *calls != 0 {
		t.Fatalf("preflight ran %d times for a spec without references", *calls)
	}
	for _, w := range res.Argv {
		if strings.Contains(w, "op-sa") || strings.HasPrefix(w, "OP_SA_NAME=") {
			t.Fatalf("no op-sa wrap expected: %q", res.Argv)
		}
	}
}

func TestLaunchRefusedWhenOpSANotReady(t *testing.T) {
	for _, st := range [][2]string{{"no", "no-token"}, {"no", "token-mode"}, {"unknown", "unobservable"}} {
		stubOpSA(t, st[0], st[1], "")
		f := &FakeRunner{}
		res, err := Launch(context.Background(), f, secretSpec(KindJob, map[string]string{"TOKEN_REF": "op://v/i/f"}))
		if err != nil || res.State != "refused" || !strings.Contains(res.Reason, st[0]+": "+st[1]) {
			t.Fatalf("%v: want refused naming the state, got %+v %v", st, res, err)
		}
		if strings.Contains(res.Reason, "op://v/i/f") {
			t.Fatalf("reason echoes the reference: %q", res.Reason)
		}
		if len(f.Calls) != 0 {
			t.Fatalf("%v: nothing may run before the refusal, ran %q", st, f.Calls)
		}
	}
}
