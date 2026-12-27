package relayrev

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestCounterAddAndOther: each known outcome counts under its own name and
// anything else (a status reason, remote text, empty) under "other".
func TestCounterAddAndOther(t *testing.T) {
	var c Counter
	for _, o := range []string{OutcomeOK, OutcomeOK, ReasonNoAddress, "http_503", "node-1.example.invalid: refused", ""} {
		c.Add(o)
	}
	want := map[string]int64{"ok": 2, "no_address": 1, "other": 3}
	if got := c.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot = %v, want %v", got, want)
	}
	var nilc *Counter
	nilc.Add("ok") // must not panic
	if len(nilc.Snapshot()) != 0 {
		t.Fatal("nil counter has counts")
	}
}

// TestOutcomeVocabularyMatchesReasons keeps accounting.RelayPollOutcomes in
// step with the Reason constants: a new reason added here but not there would
// be exported as "other".
func TestOutcomeVocabularyMatchesReasons(t *testing.T) {
	for _, r := range []string{OutcomeOK, ReasonTimeout, ReasonUnreachable, ReasonNoAddress, ReasonNoBuild, ReasonBadBuild, ReasonReadBody, "other"} {
		found := false
		for _, o := range accounting.RelayPollOutcomes {
			found = found || o == r
		}
		if !found {
			t.Errorf("%q missing from accounting.RelayPollOutcomes", r)
		}
	}
	if len(accounting.RelayPollOutcomes) != 8 {
		t.Errorf("vocabulary = %v, want 8 outcomes", accounting.RelayPollOutcomes)
	}
}

// TestPollerCountsOutcomes: one poll of three hosts counts one ok, one
// no_address and one unexpected status (other); Logf is still written.
func TestPollerCountsOutcomes(t *testing.T) {
	c := &clock{t: t0}
	st := &snapStore{snaps: []model.HostSnapshot{
		host("node-1", model.TagAgentHost, "good.example.invalid"),
		host("node-2", model.TagAgentHost, ""),
		host("node-3", model.TagAgentHost, "bad.example.invalid"),
	}}
	fetch := func(_ context.Context, url string) (int, []byte, error) {
		if strings.Contains(url, "bad.example") {
			return 503, nil, nil
		}
		return 200, []byte(okBody), nil
	}
	var logs []string
	p := newPoller(st, fetch, c)
	p.Polls = &Counter{}
	p.Logf = func(f string, a ...any) { logs = append(logs, f) }
	if err := p.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"ok": 1, "no_address": 1, "other": 1}
	if got := p.Polls.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("counts = %v, want %v", got, want)
	}
	if len(logs) != 1 {
		t.Fatalf("logs = %v, want the one poll summary line", logs)
	}
}
