package launch

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

// A 64-character placement id is the longest the agent's rule accepts: Stop
// runs the runner exactly once with that id after --placement-id.
func TestStopAccepts64CharPlacementID(t *testing.T) {
	id := strings.Repeat("a", 64)
	if !placementRe.MatchString(id) {
		t.Fatalf("test setup: %d-char id does not match %s", len(id), placementRe)
	}
	f := &fakeRunner{}
	if err := (&SSH{Runner: f}).Stop(context.Background(), host, "job", id); err != nil {
		t.Fatalf("Stop with 64-char id: %v", err)
	}
	want := wantArgv(defOpts, "stop", "--kind", "job", "--placement-id", id)
	if len(f.calls) != 1 || !reflect.DeepEqual(gotArgv(f.calls[0]), want) {
		t.Fatalf("calls = %+v, want one call with argv %v", f.calls, want)
	}
	// Control: 65 characters is refused before the runner is touched.
	f2 := &fakeRunner{}
	if err := (&SSH{Runner: f2}).Stop(context.Background(), host, "job", id+"a"); err == nil || len(f2.calls) != 0 {
		t.Fatalf("65-char id: err = %v, runner calls = %d", err, len(f2.calls))
	}
}

// ExecInputRunner keeps exactly the first stderrKeep (400) bytes of stderr in
// its error: byte 400 is present, byte 401 is not.
func TestExecInputRunnerStderrCapIsExactly400Bytes(t *testing.T) {
	if stderrKeep != 400 {
		t.Fatalf("stderrKeep = %d, want 400", stderrKeep)
	}
	// 1000 bytes of stderr: 400 'a', one 'Z' at byte 401, 599 'b'.
	script := "head -c 400 /dev/zero | tr '\\0' a >&2; printf Z >&2; head -c 599 /dev/zero | tr '\\0' b >&2; exit 1"
	_, err := ExecInputRunner{}.RunInput(context.Background(), nil, "sh", "-c", script)
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	kept := strings.Repeat("a", 400)
	if !strings.HasSuffix(msg, ": "+kept) {
		t.Fatalf("error does not end with exactly the first 400 bytes of stderr (len %d): %.80q", len(msg), msg)
	}
	if strings.Contains(msg, "Z") || strings.Contains(msg, "b") {
		t.Fatalf("error contains stderr past byte 400: %.80q", msg)
	}
	if want := "sh: exit status 1: " + kept; msg != want {
		t.Fatalf("error = %.60q..., want %.60q... (len %d vs %d)", msg, want, len(msg), len(want))
	}
}

// Whitespace-only stdout is treated as no reply at all, whether or not the
// runner also errored: State "unknown", Reason "transport: <cause>", and a
// non-nil error so the controller never retries the launch.
func TestWhitespaceOnlyStdoutIsTransportUnknown(t *testing.T) {
	tests := []struct {
		name       string
		out        []byte
		err        error
		wantReason string
	}{
		{"whitespace with runner error", []byte("  \n\t\r\n"), errors.New("ssh: exit status 255"), "transport: ssh: exit status 255"},
		{"whitespace with nil error", []byte(" \n"), nil, "transport: empty reply"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{out: tc.out, err: tc.err}
			res, err := (&SSH{Runner: f}).Launch(context.Background(), host, spec)
			if err == nil {
				t.Fatal("want a non-nil error")
			}
			if res.State != "unknown" || res.Reason != tc.wantReason {
				t.Errorf("State = %q Reason = %q, want unknown / %q", res.State, res.Reason, tc.wantReason)
			}
			if res.Schema != agent.SchemaLaunch || res.Unit != spec.Unit() {
				t.Errorf("Schema = %q Unit = %q", res.Schema, res.Unit)
			}
			if len(f.calls) != 1 {
				t.Errorf("runner calls = %d, want 1", len(f.calls))
			}
		})
	}
}
