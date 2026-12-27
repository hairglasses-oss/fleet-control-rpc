package probe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const maskedShow = `Id=sleep.target
LoadState=masked
UnitFileState=masked

Id=suspend.target
LoadState=masked
UnitFileState=masked

Id=hibernate.target
LoadState=masked
UnitFileState=masked

Id=hybrid-sleep.target
LoadState=masked
UnitFileState=masked
`

func staticShow(target string) string {
	return strings.Replace(maskedShow, "Id="+target+"\nLoadState=masked\nUnitFileState=masked",
		"Id="+target+"\nLoadState=static\nUnitFileState=static", 1)
}

type hostCase struct {
	name       string
	files      map[string]string // path under root -> body
	systemctl  string            // "" = no fixture, "ERR" = .err
	wantState  string
	wantValue  string
	wantReason string // substring
	wantFacts  map[string]string
}

func battery(name string) map[string]string {
	return map[string]string{
		"/sys/class/power_supply/" + name + "/type": "Battery\n",
	}
}

func merge(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func mains(online string) map[string]string {
	return map[string]string{
		"/sys/class/power_supply/AC/type":   "Mains\n",
		"/sys/class/power_supply/AC/online": online + "\n",
	}
}

func lid(v string) map[string]string {
	return map[string]string{"/etc/systemd/logind.conf.d/50-lid.conf": "[Login]\nHandleLidSwitch=" + v + "\n"}
}

func TestCollectHostClass(t *testing.T) {
	cases := []hostCase{
		{
			name: "desktop all masked", files: map[string]string{"/sys/class/dmi/id/chassis_type": "3\n"},
			systemctl: maskedShow, wantState: StateObserved, wantValue: "alwayson", wantReason: "desktop",
			wantFacts: map[string]string{"host.chassis_type": "3", "host.power_source": "no-battery", "host.sleep_masked": "true", "host.lid_ignore": "n/a"},
		},
		{
			name: "laptop on AC masked lid ignore", files: merge(battery("BAT0"), mains("1"), lid("ignore"), map[string]string{"/sys/class/dmi/id/chassis_type": "10\n"}),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "alwayson",
			wantFacts: map[string]string{"host.chassis_type": "10", "host.power_source": "ac", "host.lid_ignore": "true"},
		},
		{
			name: "laptop sleep targets static", files: merge(battery("BAT0"), mains("1"), lid("ignore")),
			systemctl: staticShow("suspend.target"), wantState: StateObserved, wantValue: "mobile", wantReason: "suspend.target=static",
			wantFacts: map[string]string{"host.sleep_masked": "false"},
		},
		{
			name: "laptop on battery", files: merge(battery("BAT0"), mains("0"), lid("ignore")),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "mobile", wantReason: "on battery",
			wantFacts: map[string]string{"host.power_source": "battery"},
		},
		{
			name: "laptop battery no mains listed", files: merge(battery("BAT0"), lid("ignore")),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "mobile", wantReason: "no Mains supply",
		},
		{
			name: "laptop lid unset", files: merge(battery("BAT0"), mains("1")),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "mobile", wantReason: "HandleLidSwitch not set",
			wantFacts: map[string]string{"host.lid_ignore": "false"},
		},
		{
			name: "laptop lid suspend", files: merge(battery("BAT0"), mains("1"), lid("suspend")),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "mobile", wantReason: "HandleLidSwitch=suspend",
		},
		{
			name: "laptop lid last assignment wins", files: merge(battery("BAT0"), mains("1"), map[string]string{
				"/etc/systemd/logind.conf":                "[Login]\nHandleLidSwitch=suspend\n",
				"/etc/systemd/logind.conf.d/10-a.conf":    "[Login]\nHandleLidSwitch=suspend\n",
				"/etc/systemd/logind.conf.d/20-b.conf":    "[Login]\n#HandleLidSwitch=suspend\nHandleLidSwitch=ignore\n",
				"/etc/systemd/logind.conf.d/30-other.txt": "[Login]\nHandleLidSwitch=suspend\n",
			}),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "alwayson",
		},
		{
			name: "laptop lid later dropin overrides to suspend", files: merge(battery("BAT0"), mains("1"), map[string]string{
				"/etc/systemd/logind.conf":             "[Login]\nHandleLidSwitch=ignore\n",
				"/etc/systemd/logind.conf.d/99-x.conf": "[Login]\nHandleLidSwitch=suspend\n",
			}),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "mobile", wantReason: "99-x.conf",
		},
		{
			name: "lid ignore in wrong section is not honoured", files: merge(battery("BAT0"), mains("1"), map[string]string{
				"/etc/systemd/logind.conf": "[Other]\nHandleLidSwitch=ignore\n",
			}),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "mobile", wantReason: "not set",
		},
		{
			name: "lid in main logind.conf only", files: merge(battery("BAT0"), mains("1"), map[string]string{
				"/etc/systemd/logind.conf": "# c\n[Login]\n HandleLidSwitch = ignore \n",
			}),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "alwayson",
		},
		{
			name: "peripheral battery ignored", files: merge(map[string]string{
				"/sys/class/power_supply/hid-x/type":  "Battery\n",
				"/sys/class/power_supply/hid-x/scope": "Device\n",
			}),
			systemctl: maskedShow, wantState: StateObserved, wantValue: "alwayson",
		},
		{
			name: "systemctl fails", files: nil, systemctl: "ERR",
			wantState: StateUnknown, wantReason: "systemctl show",
			wantFacts: map[string]string{"host.sleep_masked": "unknown"},
		},
		{
			name: "systemctl no fixture", files: nil, systemctl: "",
			wantState: StateUnknown, wantReason: "systemctl show",
		},
		{
			name: "systemctl output empty", files: nil, systemctl: "",
			wantState: StateUnknown,
		},
		{
			name: "systemctl output malformed", files: nil, systemctl: "garbage\nno equals\n",
			wantState: StateUnknown, wantReason: "lacks LoadState",
		},
		{
			name: "systemctl missing one target", files: nil,
			systemctl: strings.Replace(maskedShow, "Id=hybrid-sleep.target\nLoadState=masked\nUnitFileState=masked\n", "", 1),
			wantState: StateUnknown, wantReason: "hybrid-sleep.target",
		},
		{
			name: "mains online unreadable value", files: merge(battery("BAT0"), map[string]string{
				"/sys/class/power_supply/AC/type":   "Mains\n",
				"/sys/class/power_supply/AC/online": "x\n",
			}, lid("ignore")),
			systemctl: maskedShow, wantState: StateUnknown, wantReason: "unreadable or malformed",
		},
		{
			name: "power supply type unreadable", files: map[string]string{
				"/sys/class/power_supply/BAT0/capacity": "50\n",
			},
			systemctl: maskedShow, wantState: StateUnknown, wantReason: "BAT0/type",
		},
		{
			name: "laptop logind unreadable (directory in place of file)", files: merge(battery("BAT0"), mains("1"), map[string]string{
				"/etc/systemd/logind.conf.d/50-lid.conf/x": "y",
			}),
			systemctl: maskedShow, wantState: StateUnknown, wantReason: "logind config unreadable",
		},
		{
			name: "observed failure beats unknown", files: merge(battery("BAT0"), mains("0"), lid("ignore")),
			systemctl: "ERR", wantState: StateObserved, wantValue: "mobile", wantReason: "on battery",
		},
		{
			name: "empty tree", files: nil, systemctl: "",
			wantState: StateUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for p, body := range tc.files {
				mustWrite(t, filepath.Join(dir, p), body)
			}
			switch tc.systemctl {
			case "":
			case "ERR":
				mustWrite(t, filepath.Join(dir, "cmd", "systemctl.show.err"), "")
			default:
				mustWrite(t, filepath.Join(dir, "cmd", "systemctl.show.out"), tc.systemctl)
			}
			facts := map[string]string{}
			got := collectHostClass(context.Background(), FixtureSource{Dir: dir}, facts)
			if got.Axis != AxisHost {
				t.Fatalf("axis = %q", got.Axis)
			}
			if got.State != tc.wantState || got.Value != tc.wantValue {
				t.Fatalf("got %s/%q (%s), want %s/%q", got.State, got.Value, got.Reason, tc.wantState, tc.wantValue)
			}
			if tc.wantReason != "" && !strings.Contains(got.Reason, tc.wantReason) {
				t.Errorf("reason %q lacks %q", got.Reason, tc.wantReason)
			}
			if got.State == StateUnknown && got.Reason == "" {
				t.Error("unknown without reason")
			}
			for k, v := range tc.wantFacts {
				if facts[k] != v {
					t.Errorf("fact %s = %q, want %q", k, facts[k], v)
				}
			}
		})
	}
}

func TestCollectHostClassNilFacts(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "cmd", "systemctl.show.out"), maskedShow)
	got := collectHostClass(context.Background(), FixtureSource{Dir: dir}, nil)
	if got.Value != "alwayson" {
		t.Fatalf("got %+v", got)
	}
}

func TestCollectHostClassEvidence(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "sys/class/dmi/id/chassis_type"), "3\n")
	mustWrite(t, filepath.Join(dir, "cmd", "systemctl.show.out"), maskedShow)
	got := collectHostClass(context.Background(), FixtureSource{Dir: dir}, map[string]string{})
	if got.Evidence["chassis_type"] != "3" {
		t.Errorf("chassis_type evidence = %q", got.Evidence["chassis_type"])
	}
	if !strings.Contains(got.Evidence["lid_ignore"], "vacuous") {
		t.Errorf("lid_ignore evidence = %q", got.Evidence["lid_ignore"])
	}
	if got.Evidence["loadstate:sleep.target"] != "masked" {
		t.Errorf("loadstate evidence missing: %v", got.Evidence)
	}
}

func TestCollectHostClassNode1Fixture(t *testing.T) {
	root := filepath.Join("testdata", "host-node-1-like")
	facts := map[string]string{}
	got := collectHostClass(context.Background(), FixtureSource{Dir: root}, facts)
	if got.State != StateObserved || got.Value != "alwayson" {
		t.Fatalf("node-1 = %s/%q (%s)", got.State, got.Value, got.Reason)
	}
	if got.Evidence["chassis_type"] != "3" || facts["host.chassis_type"] != "3" {
		t.Errorf("chassis evidence: %v %v", got.Evidence, facts)
	}
	if facts["host.sleep_masked"] != "true" || facts["host.power_source"] != "no-battery" {
		t.Errorf("facts = %v", facts)
	}
}

func TestCollectHostClassFixtureTrees(t *testing.T) {
	cases := []struct {
		dir, state, value string
	}{
		{"host-laptop-static", StateObserved, "mobile"},
		{"host-systemctl-err", StateUnknown, ""},
		{"host-laptop-alwayson", StateObserved, "alwayson"},
	}
	for _, tc := range cases {
		t.Run(tc.dir, func(t *testing.T) {
			if _, err := os.Stat(filepath.Join("testdata", tc.dir)); err != nil {
				t.Fatal(err)
			}
			got := collectHostClass(context.Background(), FixtureSource{Dir: filepath.Join("testdata", tc.dir)}, map[string]string{})
			if got.State != tc.state || got.Value != tc.value {
				t.Fatalf("%s = %s/%q (%s)", tc.dir, got.State, got.Value, got.Reason)
			}
		})
	}
}
