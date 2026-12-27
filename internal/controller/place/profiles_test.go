package place

import (
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestProfileExpandGate(t *testing.T) {
	got, err := ExpandProfile(model.Request{Profile: "gate"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Classes) != 2 || got.Classes["cpu"] != "std+" || got.Classes["host"] != "alwayson" {
		t.Errorf("gate classes %v, want {cpu:std+ host:alwayson}", got.Classes)
	}
	if got.Preemptible == nil || !*got.Preemptible {
		t.Errorf("gate preemptible %v, want true", got.Preemptible)
	}
}

func TestProfileExplicitWins(t *testing.T) {
	f := false
	in := model.Request{
		Profile: "marathon", Classes: map[string]string{"mem": "xl"},
		Forbid: map[string]string{"cpu": "std"}, Preemptible: &f,
	}
	got, err := ExpandProfile(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Classes["mem"] != "xl" || got.Classes["host"] != "alwayson" || got.Classes["net"] != "direct" {
		t.Errorf("classes %v", got.Classes)
	}
	if got.Forbid["cpu"] != "std" || got.Forbid["net"] != "relay" {
		t.Errorf("forbid %v", got.Forbid)
	}
	if got.Preemptible == nil || *got.Preemptible {
		t.Errorf("explicit preemptible=false lost: %v", got.Preemptible)
	}
	// The caller's maps are not modified.
	if len(in.Classes) != 1 || len(in.Forbid) != 1 {
		t.Errorf("input mutated: %v %v", in.Classes, in.Forbid)
	}
}

func TestProfileUnknownAndRefused(t *testing.T) {
	if _, err := ExpandProfile(model.Request{Profile: "bogus"}); err == nil || !strings.Contains(err.Error(), "unknown profile") || strings.Contains(err.Error(), "bogus") {
		t.Errorf("unknown profile: %v (must refuse without echoing the value)", err)
	}
	if _, err := ExpandProfile(model.Request{Profile: "backup"}); err == nil || !strings.Contains(err.Error(), "tag:svc") {
		t.Errorf("backup: %v", err)
	}
	got, err := ExpandProfile(model.Request{Classes: map[string]string{"cpu": "perf"}})
	if err != nil || got.Preemptible != nil || got.Forbid != nil || got.Classes["cpu"] != "perf" {
		t.Errorf("no profile must pass through unchanged: %+v %v", got, err)
	}
}

func TestProfileEveryRowExpands(t *testing.T) {
	for name, p := range Profiles {
		got, err := ExpandProfile(model.Request{Profile: name})
		if p.Refuse != "" {
			if err == nil {
				t.Errorf("%s: refused profile expanded", name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for a := range got.Classes {
			if !knownAxis(a) {
				t.Errorf("%s: class axis %q is not a label axis", name, a)
			}
		}
		for a := range got.Forbid {
			if !knownAxis(a) {
				t.Errorf("%s: forbid axis %q is not a label axis", name, a)
			}
		}
	}
}

func TestProfileForbidRejects(t *testing.T) {
	req, err := ExpandProfile(model.Request{Profile: "marathon"})
	if err != nil {
		t.Fatal(err)
	}
	ok := snapOf("node-1")
	if c := Eligible(ok, req, t0, okReceipt("node-1")); !c.Eligible {
		t.Fatalf("control: marathon on a perf/xl/lan host rejected: %v", c.Reasons)
	}
	battery := snapOf("node-3")
	battery.Labels["cpu"] = lbl("cpu", "low")
	c := Eligible(battery, req, t0, okReceipt("node-3"))
	if c.Eligible || c.Cause != "class" || !strings.Contains(strings.Join(c.Reasons, ";"), "class cpu=low forbidden") {
		t.Errorf("cpu=low host: eligible=%v cause=%s reasons=%v", c.Eligible, c.Cause, c.Reasons)
	}
	// A missing or unknown label on a forbidden axis is not evidence of absence.
	noCPU := snapOf("node-4")
	delete(noCPU.Labels, "cpu")
	if c := Eligible(noCPU, req, t0, okReceipt("node-4")); c.Eligible || !strings.Contains(strings.Join(c.Reasons, ";"), "forbid cpu=low: label unknown") {
		t.Errorf("missing cpu label: eligible=%v reasons=%v", c.Eligible, c.Reasons)
	}
	unk := snapOf("node-4")
	unk.Labels["cpu"] = lbl("cpu", "unknown:probe failed")
	if c := Eligible(unk, req, t0, okReceipt("node-4")); c.Eligible {
		t.Errorf("unknown cpu label passed a forbid: %v", c.Reasons)
	}
	bad := model.Request{Forbid: map[string]string{"colour": "red"}}
	if c := Eligible(snapOf("node-1"), bad, t0, okReceipt("node-1")); c.Eligible {
		t.Errorf("forbid on an unknown axis passed")
	}
}

func TestMarathonCap(t *testing.T) {
	snaps := []model.HostSnapshot{snapOf("node-1"), snapOf("node-2"), snapOf("node-3")} // 4 seats each
	mob := snapOf("node-9")
	mob.Host.Tag = model.TagMobile
	snaps = append(snaps, mob) // mobile seats do not count
	cap, total := MarathonCap(snaps)
	if total != 12 || cap != 8 {
		t.Fatalf("cap %d of %d, want 8 of 12", cap, total)
	}
	if ok, _ := MarathonAdmits(snaps, 7); !ok {
		t.Errorf("8th marathon refused under a cap of 8")
	}
	ok, why := MarathonAdmits(snaps, 8)
	if ok || !strings.HasPrefix(why, "quota: marathon cap 8 of 12 seats (70%)") {
		t.Errorf("9th marathon: ok=%v why=%q", ok, why)
	}
	if ok, _ := MarathonAdmits(nil, 0); ok {
		t.Errorf("a fleet with no seats admitted a marathon")
	}
}

// An explicit preemptible that differs from the profile's value survives.
func TestProfilePreemptibleExplicitFalseOnGate(t *testing.T) {
	f := false
	got, err := ExpandProfile(model.Request{Profile: "gate", Preemptible: &f})
	if err != nil || got.Preemptible == nil || *got.Preemptible {
		t.Errorf("gate with explicit preemptible=false: %v %v", got.Preemptible, err)
	}
}

func TestProfilePreprocessRequiresObj(t *testing.T) {
	got, err := ExpandProfile(model.Request{Profile: "preprocess"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Classes) != 2 || got.Classes["st"] != "obj" || got.Classes["net"] != "direct" {
		t.Fatalf("preprocess classes %v, want {st:obj net:direct}", got.Classes)
	}
	if len(got.Forbid) != 1 || got.Forbid["net"] != "relay" || got.Preemptible == nil || !*got.Preemptible {
		t.Fatalf("preprocess forbid=%v preemptible=%v", got.Forbid, got.Preemptible)
	}
	withObj := snapOf("node-1")
	withObj.Labels["st"] = lbl("st", "home,obj,shared")
	if c := Eligible(withObj, got, t0, okReceipt("node-1")); !c.Eligible {
		t.Fatalf("host with obj rejected: %v", c.Reasons)
	}
	noObj := snapOf("node-2")
	noObj.Labels["st"] = lbl("st", "home,local")
	c := Eligible(noObj, got, t0, okReceipt("node-2"))
	if c.Eligible || c.Cause != "class" || !strings.Contains(strings.Join(c.Reasons, ";"), "missing obj") {
		t.Fatalf("host without obj: eligible=%v cause=%s reasons=%v", c.Eligible, c.Cause, c.Reasons)
	}
}
