package agent

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func b15Script(cgroups map[string]launchScript) map[string]launchScript {
	s := map[string]launchScript{"systemd-run": {}, showCall: {out: showActive}, panesCall: {out: "101\n102\n"}}
	for k, v := range cgroups {
		s[k] = v
	}
	return s
}

func TestLaunchCgroupUnderSliceStaysStarted(t *testing.T) {
	under := "0::/user.slice/user-1000.slice/user@1000.service/agent.slice/agent-agent_p_0001.slice/tmux-spawn-1.scope\n"
	f := &launchFakeRunner{script: b15Script(map[string]launchScript{
		"cat /proc/101/cgroup": {out: under},
		"cat /proc/102/cgroup": {err: errors.New("no such process")},
	})}
	res, err := Launch(context.Background(), f, goodSpec())
	if err != nil || res.State != "started" || res.Reason != "" {
		t.Fatalf("state/reason = %q/%q err=%v", res.State, res.Reason, err)
	}
	want := []CgroupObs{
		{Pid: 101, Path: strings.TrimSpace(strings.TrimPrefix(under, "0::")), Verdict: "under"},
		{Pid: 102, Verdict: "unread"}, // unreadable is not evidence of an escape
	}
	if !reflect.DeepEqual(res.Cgroups, want) {
		t.Fatalf("cgroups = %+v, want %+v", res.Cgroups, want)
	}
}

func TestLaunchCgroupEscapeIsUnknownNotFailed(t *testing.T) {
	f := &launchFakeRunner{script: b15Script(map[string]launchScript{
		"cat /proc/101/cgroup": {out: "0::/user.slice/user-1000.slice/user@1000.service/agent-agent_p_0001.slice/tmux-spawn-1.scope\n"},
		"cat /proc/102/cgroup": {out: "0::/user.slice/user-1000.slice/session-3.scope\n"},
	})}
	res, err := Launch(context.Background(), f, goodSpec())
	if err != nil {
		t.Fatal(err)
	}
	if res.State != "unknown" || !strings.HasPrefix(res.Reason, "cgroup-escape: pid 102 in /user.slice/user-1000.slice/session-3.scope, want under agent-agent_p_0001.slice") {
		t.Fatalf("state/reason = %q/%q", res.State, res.Reason)
	}
	if len(res.Cgroups) != 2 || res.Cgroups[0].Verdict != "under" || res.Cgroups[1].Verdict != "escaped" {
		t.Fatalf("cgroups = %+v", res.Cgroups)
	}
	// A slice name that is only a prefix of the real one is not "under" it.
	f2 := &launchFakeRunner{script: b15Script(map[string]launchScript{
		"cat /proc/101/cgroup": {out: "0::/user.slice/agent-agent_p_0001.slice-other/x.scope\n"},
		"cat /proc/102/cgroup": {err: errors.New("gone")},
	})}
	if res, _ := Launch(context.Background(), f2, goodSpec()); res.State != "unknown" {
		t.Fatalf("prefix-named slice counted as under: %+v", res.Cgroups)
	}
}

func TestLaunchFailedScopeSkipsCgroupCheck(t *testing.T) {
	f := &launchFakeRunner{script: map[string]launchScript{"systemd-run": {}, showCall: {out: "ActiveState=inactive\nSubState=dead\n"}, panesCall: {out: "9\n"}}}
	res, _ := Launch(context.Background(), f, goodSpec())
	if res.State != "failed" || res.Cgroups != nil || slices.Contains(f.names(), "cat") {
		t.Fatalf("state %q cgroups %+v calls %v", res.State, res.Cgroups, f.names())
	}
}

func TestLaunchScopePropsByKind(t *testing.T) {
	agentArgv := launchArgv(goodSpec())
	for _, p := range []string{"RuntimeMaxSec=45000", "TimeoutStopSec=60", "ManagedOOMPreference=avoid"} {
		if !slices.Contains(agentArgv, p) {
			t.Errorf("agent argv lacks %s: %q", p, agentArgv)
		}
	}
	job := goodSpec()
	job.Kind = KindJob
	jobArgv := launchArgv(job)
	if !slices.Contains(jobArgv, "RuntimeMaxSec=45000") || !slices.Contains(jobArgv, "TimeoutStopSec=60") {
		t.Errorf("job argv lacks the ceilings: %q", jobArgv)
	}
	if slices.Contains(jobArgv, "ManagedOOMPreference=avoid") {
		t.Errorf("a job must stay an oomd candidate before agents: %q", jobArgv)
	}
	for _, s := range []LaunchSpec{goodSpec(), job} {
		if !slices.Contains(resourceProps(s), "IOAccounting=yes") {
			t.Errorf("%s slice props lack IOAccounting: %q", s.Kind, resourceProps(s))
		}
	}
	if ScopeRuntimeMax.Hours() <= 12 {
		t.Errorf("the hard ceiling %v must sit above the 12 h soft deadline", ScopeRuntimeMax)
	}
}

func TestWithInboundAccept(t *testing.T) {
	acc := InboundAcceptSettings
	cases := []struct {
		in, want []string
	}{
		{[]string{"claude", "--resume"}, []string{"claude", "--settings", acc, "--resume"}},
		{[]string{"/usr/bin/claude"}, []string{"/usr/bin/claude", "--settings", acc}},
		{[]string{"claude", "--settings", "/x.json"}, []string{"claude", "--settings", "/x.json"}},
		{[]string{"claude", "--settings={}"}, []string{"claude", "--settings={}"}},
		{[]string{"hg-claude-launch", "--resume"}, []string{"hg-claude-launch", "--resume"}},
		{[]string{"codex"}, []string{"codex"}},
		{nil, nil},
	}
	for _, c := range cases {
		in := slices.Clone(c.in)
		if got := withInboundAccept(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("withInboundAccept(%q) = %q, want %q", c.in, got, c.want)
		}
		if !reflect.DeepEqual(in, c.in) {
			t.Errorf("input mutated: %q", c.in)
		}
	}
	// A job running claude is a batch command: no inbound setting is added.
	job := goodSpec()
	job.Kind = KindJob
	if strings.Contains(strings.Join(launchArgv(job), " "), "crossSessionInbound") {
		t.Errorf("job argv carries the inbound setting")
	}
}
