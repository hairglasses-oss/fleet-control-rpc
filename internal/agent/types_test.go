package agent

import "testing"

func TestUnitNames(t *testing.T) {
	s := LaunchSpec{Kind: KindJob, PlacementID: "ci-0001"}
	if s.Unit() != "job-ci-0001.scope" || s.TmuxSession() != "job-ci-0001" {
		t.Fatalf("%q %q", s.Unit(), s.TmuxSession())
	}
}
