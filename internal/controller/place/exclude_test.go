package place

import (
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// a host on the exclusion list is never chosen, even when it is the
// only otherwise-eligible host and the request names it in PreferHid. The
// red control is the same snapshot under an ordinary hid, which must be
// eligible: it proves the rejection comes from the exclusion and nothing else.
func TestExcludedHostNeverPlaced(t *testing.T) {
	rc := func(hid string) Receipt { return okReceipt(hid) }
	for _, hid := range []string{"home-pc", "laptop-2", "laptop-1", "restricted-tenant-mbp"} {
		bad := snapOf(hid)

		// Red control: identical snapshot, ordinary name, is placeable.
		ctl := snapOf("node-9")
		if c := Eligible(ctl, model.Request{}, t0, okReceipt("node-9")); !c.Eligible {
			t.Fatalf("control node-9 not eligible: %v", c.Reasons)
		}

		c := Eligible(bad, model.Request{PreferHid: hid}, t0, okReceipt(hid))
		if c.Eligible || len(c.Reasons) != 1 || !strings.HasPrefix(c.Reasons[0], "excluded: ") {
			t.Errorf("%s: eligible=%v reasons=%v; want exactly one excluded: reason", hid, c.Eligible, c.Reasons)
		}

		d := Decide([]model.HostSnapshot{bad}, model.Request{PreferHid: hid}, t0, rc)
		if d.Chosen != "" || d.Reason != "no eligible host" {
			t.Errorf("%s alone: chosen=%q reason=%q; want no eligible host", hid, d.Chosen, d.Reason)
		}
		d = Decide([]model.HostSnapshot{bad, ctl}, model.Request{PreferHid: hid}, t0, rc)
		if d.Chosen != "node-9" {
			t.Errorf("%s preferred: chosen=%q; want node-9", hid, d.Chosen)
		}
	}
}

// The name rules match registry_name and the ssh alias too, not only the hid.
func TestExcludedByOtherNames(t *testing.T) {
	a := snapOf("x1")
	a.Host.RegistryName = "laptop-2"
	b := snapOf("x2")
	b.Host.SSHAlias = "home-pc"
	for _, s := range []model.HostSnapshot{a, b} {
		if c := Eligible(s, model.Request{}, t0, okReceipt(s.Host.Hid)); c.Eligible {
			t.Errorf("%s eligible; want excluded", s.Host.Hid)
		}
	}
}

// DecideWith adds the registry-derived exclusion: an alias (node-7 is also known
// as home-pc), a non-personal owner_class, and no registry row at all.
// studio-host-6 keeps its alias workstation-beta and is placeable (fleet-standard
// host now), so it is chosen when preferred.
func TestDecideWithRegistryPolicy(t *testing.T) {
	reg := []model.RegistryHost{
		{Hid: "node-1", OwnerClass: "personal", Scope: "personal"},
		{Hid: "node-7", OwnerClass: "personal", Scope: "personal", Aliases: []string{"home-pc"}},
		{Hid: "studio-host-6", OwnerClass: "personal", Scope: "personal", Aliases: []string{"workstation-beta"}},
		{Hid: "fenced-host-1", OwnerClass: "third-party-shared", Scope: "studio"},
	}
	ex := exclude.FromRegistry(reg)
	rc := func(hid string) Receipt { return okReceipt(hid) }
	snaps := []model.HostSnapshot{snapOf("node-7"), snapOf("fenced-host-1"), snapOf("node-9"), snapOf("node-1")}
	d := DecideWith(snaps, model.Request{PreferHid: "node-7"}, t0, rc, ex)
	if d.Chosen != "node-1" {
		t.Fatalf("chosen=%q; want node-1", d.Chosen)
	}
	if d6 := DecideWith(append(snaps, snapOf("studio-host-6")), model.Request{PreferHid: "studio-host-6"}, t0, rc, ex); d6.Chosen != "studio-host-6" {
		t.Errorf("preferred studio-host-6: chosen=%q reason=%q; want studio-host-6", d6.Chosen, d6.Reason)
	}
	want := map[string]string{"node-7": "home-pc", "fenced-host-1": "owner_class third-party-shared", "node-9": "no registry row"}
	for _, c := range d.Candidates {
		w, ok := want[c.Hid]
		if !ok {
			continue
		}
		if c.Eligible || len(c.Reasons) != 1 || !strings.Contains(c.Reasons[0], w) {
			t.Errorf("%s: eligible=%v reasons=%v; want one reason containing %q", c.Hid, c.Eligible, c.Reasons, w)
		}
	}
	// Without the registry policy the same node-9 snapshot is eligible: the
	// "no registry row" rule only applies once a registry is loaded.
	if c := Eligible(snapOf("node-9"), model.Request{}, t0, okReceipt("node-9")); !c.Eligible {
		t.Errorf("node-9 under zero policy: %v", c.Reasons)
	}
}
