package agent

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestFinalUsageRequiresEmptyOwnedSlice(t *testing.T) {
	const list = "systemctl --user list-units --all --plain --no-legend --output=json agent-agent_*.slice agent-job_*.slice"
	const show = "systemctl --user show agent-job_build_7.slice -p Id,TasksCurrent,CPUUsageNSec,MemoryPeak,IOReadBytes,IOWriteBytes"
	props := "Id=agent-job_build_7.slice\nTasksCurrent=0\nCPUUsageNSec=2500000000\nMemoryPeak=4096\nIOReadBytes=12\nIOWriteBytes=34\n"
	for _, tc := range []struct {
		name, props string
		live        bool
		want        bool
	}{
		{"final", props, false, true},
		{"live scope", props, true, false},
		{"remaining pane", strings.Replace(props, "TasksCurrent=0", "TasksCurrent=1", 1), false, false},
		{"unknown tasks", strings.Replace(props, "TasksCurrent=0", "TasksCurrent=[not set]", 1), false, false},
		{"wrong identity", strings.Replace(props, "Id=agent-job_build_7.slice", "Id=agent.slice", 1), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &launchFakeRunner{script: map[string]launchScript{list: {out: `[{"unit":"agent-job_build_7.slice"},{"unit":"agent.slice"}]`}, show: {out: tc.props}}}
			var live []UnitState
			if tc.live {
				live = []UnitState{{Unit: "job-build-7.scope", Active: true}}
			}
			u, err := ListFinalUsage(context.Background(), f, live)
			if err != nil || (len(u) == 1) != tc.want {
				t.Fatalf("usage %+v err %v", u, err)
			}
			if tc.want && (u[0].CPUSeconds == nil || *u[0].CPUSeconds != 2.5 || u[0].PeakRSSBytes == nil || *u[0].PeakRSSBytes != 4096 || u[0].IOBytes == nil || *u[0].IOBytes != 46 || u[0].PlacementID != "build-7") {
				t.Fatalf("counters %+v", u[0])
			}
		})
	}
	// Unknown, negative and overflowing counters never turn into zero.
	f := &launchFakeRunner{script: map[string]launchScript{list: {out: `[{"unit":"agent-job_build_7.slice"}]`}, show: {out: "Id=agent-job_build_7.slice\nTasksCurrent=0\nCPUUsageNSec=[not set]\nMemoryPeak=-1\nIOReadBytes=9223372036854775807\nIOWriteBytes=1\n"}}}
	if u, err := ListFinalUsage(context.Background(), f, nil); err != nil || len(u) != 1 || u[0].CPUSeconds != nil || u[0].PeakRSSBytes != nil || u[0].IOBytes != nil {
		t.Fatalf("unknown counters %+v %v", u, err)
	}
	f.script[list] = launchScript{err: errors.New("bus down")}
	if _, err := ListFinalUsage(context.Background(), f, nil); err == nil {
		t.Fatal("missing list error")
	}
}

func TestValidateFinalUsage(t *testing.T) {
	s := LaunchSpec{Kind: "job", PlacementID: "build-7"}
	good := FinalUsage{PlacementID: s.PlacementID, Unit: s.Unit(), Slice: s.PlacementSlice()}
	if err := ValidateFinalUsage(good); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*FinalUsage){
		func(u *FinalUsage) { u.Unit = "job-other.scope" },
		func(u *FinalUsage) { u.Slice = "agent.slice" },
		func(u *FinalUsage) { n := -1.0; u.CPUSeconds = &n },
		func(u *FinalUsage) { n := math.NaN(); u.CPUSeconds = &n },
		func(u *FinalUsage) { n := int64(-1); u.IOBytes = &n },
	} {
		u := good
		mutate(&u)
		if ValidateFinalUsage(u) == nil {
			t.Fatalf("accepted %+v", u)
		}
	}
}
