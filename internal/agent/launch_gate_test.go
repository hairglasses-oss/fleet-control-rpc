package agent

import (
	"strings"
	"testing"
)

func TestGateSpecPassesGateFlagsToJobExec(t *testing.T) {
	sha := strings.Repeat("c3", 20)
	s := LaunchSpec{
		Schema: SchemaLaunch, Kind: KindJob, PlacementID: "gate-1", Cmd: []string{"make", "ci"},
		GateRepo: "/srv/example/repo", GateHead: sha,
	}
	if why := Validate(s); why != "" {
		t.Fatal(why)
	}
	argv := launchArgv(s)
	pane := argv[len(argv)-1]
	want := `'fleet-host-agent' 'job-exec' '--placement-id' 'gate-1' '--gate-repo' '/srv/example/repo' '--gate-head' '` + sha + `' '--' 'make' 'ci'`
	if pane != want {
		t.Fatalf("pane command\n got %s\nwant %s", pane, want)
	}
}

func TestGateSpecRefused(t *testing.T) {
	sha := strings.Repeat("c3", 20)
	for name, s := range map[string]LaunchSpec{
		"agent":      {Schema: SchemaLaunch, Kind: KindAgent, PlacementID: "gate-2", Cmd: []string{"claude"}, GateRepo: "/r", GateHead: sha},
		"short head": {Schema: SchemaLaunch, Kind: KindJob, PlacementID: "gate-3", Cmd: []string{"true"}, GateRepo: "/r", GateHead: sha[:8]},
		"repo alone": {Schema: SchemaLaunch, Kind: KindJob, PlacementID: "gate-4", Cmd: []string{"true"}, GateRepo: "/r"},
		"relative":   {Schema: SchemaLaunch, Kind: KindJob, PlacementID: "gate-5", Cmd: []string{"true"}, GateRepo: "r", GateHead: sha},
	} {
		if Validate(s) == "" {
			t.Errorf("%s: accepted", name)
		}
	}
}
