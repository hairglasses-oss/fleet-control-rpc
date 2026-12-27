package exclude

import (
	"os"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/registry"
)

func personal(hid string) model.RegistryHost {
	return model.RegistryHost{Hid: hid, RegistryName: hid, SSHAlias: hid, OwnerClass: "personal", Scope: "personal", ContentClasses: []string{"studio"}}
}

func TestStaticNamedHosts(t *testing.T) {
	for _, n := range []string{"home-pc", "laptop-2", "laptop-1", "restricted-tenant-mbp", "x-RestrictedOrg-1"} {
		for _, h := range []model.Host{{Hid: n}, {Hid: "z", RegistryName: n}, {Hid: "z", SSHAlias: n}} {
			if r, ok := Static(h); !ok || !strings.HasPrefix(r, "excluded: ") {
				t.Errorf("Static(%+v) = %q,%v; want excluded", h, r, ok)
			}
		}
	}
	// Control: an ordinary fleet host is not excluded.
	if r, ok := Static(model.Host{Hid: "node-1", RegistryName: "studio-host", SSHAlias: "studio-host"}); ok {
		t.Errorf("node-1 excluded: %s", r)
	}
	// studio-host-6 (formerly workstation-beta) is a fleet-standard host now, under any of
	// its names.
	for _, h := range []model.Host{{Hid: "studio-host-5"}, {Hid: "node-5"}, {Hid: "z", RegistryName: "workstation-alpha"}, {Hid: "studio-host-6"}, {Hid: "z", RegistryName: "workstation-beta"}, {Hid: "z", SSHAlias: "WorkstationBeta"}} {
		if r, ok := Static(h); ok {
			t.Errorf("Static(%+v) = %q; studio-host-5/studio-host-6 must not be excluded", h, r)
		}
	}
}

func TestFromRegistry(t *testing.T) {
	alias := personal("node-7")
	alias.Aliases = []string{"home-pc"}
	node5 := personal("studio-host-5")
	node5.Aliases = []string{"node-5", "workstation-alpha"}
	node6 := personal("studio-host-6")
	node6.Aliases = []string{"workstation-beta"}
	emp := personal("corp1")
	emp.OwnerClass = "employer-managed"
	work := personal("w1")
	work.Scope = "work"
	restrictedOrg := personal("c1")
	restrictedOrg.ContentClasses = []string{"restricted-org", "studio"}
	none := personal("n1")
	none.OwnerClass = ""
	p := FromRegistry([]model.RegistryHost{personal("node-1"), alias, node5, node6, emp, work, restrictedOrg, none})
	cases := map[string]string{
		"node-7":   "home-pc",
		"corp1":    "owner_class employer-managed",
		"w1":       "scope work",
		"c1":       "restricted-org content",
		"n1":       "owner_class missing",
		"unlisted": "no registry row",
	}
	for hid, want := range cases {
		r, ok := p.Check(model.Host{Hid: hid})
		if !ok || !strings.Contains(r, want) {
			t.Errorf("Check(%s) = %q,%v; want excluded containing %q", hid, r, ok, want)
		}
	}
	if r, ok := p.Check(model.Host{Hid: "node-1"}); ok {
		t.Errorf("node-1 excluded: %s", r)
	}
	if r, ok := p.Check(model.Host{Hid: "studio-host-5"}); ok {
		t.Errorf("studio-host-5 (aliases node-5, workstation-alpha) excluded: %s", r)
	}
	if r, ok := p.Check(model.Host{Hid: "studio-host-6"}); ok {
		t.Errorf("studio-host-6 (alias workstation-beta) excluded: %s", r)
	}
	// The registry can only add: a personal row named laptop-1 is still excluded.
	if _, ok := FromRegistry([]model.RegistryHost{personal("laptop-1")}).Check(model.Host{Hid: "laptop-1"}); !ok {
		t.Error("personal laptop-1 row made laptop-1 placeable")
	}
}

func TestZeroPolicyIsStatic(t *testing.T) {
	var p Policy
	if _, ok := p.Check(model.Host{Hid: "home-pc"}); !ok {
		t.Error("zero policy admitted home-pc")
	}
	if _, ok := p.Check(model.Host{Hid: "unlisted"}); ok {
		t.Error("zero policy excluded an unlisted host; only a loaded registry may")
	}
}

func TestLiveRegistry(t *testing.T) {
	const live = "testdata/hosts.yaml"
	if _, err := os.Stat(live); err != nil {
		t.Skip("live registry absent")
	}
	hosts, err := registry.Load(live)
	if err != nil {
		t.Fatal(err)
	}
	p := FromRegistry(hosts)
	for _, hid := range []string{"home-pc", "laptop-2", "laptop-1", "fenced-host-1"} {
		if _, ok := p.Check(model.Host{Hid: hid}); !ok {
			t.Errorf("live %s not excluded", hid)
		}
	}
	node5Hid := "studio-host-5"
	for _, h := range hosts {
		if h.Hid == "studio-host-5" || h.Hid == "node-5" || h.Hid == "workstation-alpha" {
			node5Hid = h.Hid
			break
		}
	}
	for _, hid := range []string{"node-1", "node-2", "node-3", "node-4", node5Hid, "studio-host-6"} {
		if r, ok := p.Check(model.Host{Hid: hid}); ok {
			t.Errorf("live %s excluded: %s", hid, r)
		}
	}
}

// TestReasonCodes: each rule yields its own stable code, and Reason agrees with
// Check on who is excluded and with what text.
func TestReasonCodes(t *testing.T) {
	tps := personal("fenced-host-1")
	tps.OwnerClass = "third-party-shared"
	emp := personal("corp1")
	emp.OwnerClass = "employer-managed"
	work := personal("w1")
	work.Scope = "work"
	restrictedOrg := personal("c1")
	restrictedOrg.ContentClasses = []string{"restricted-org"}
	none := personal("n1")
	none.OwnerClass = ""
	alias := personal("node-7")
	alias.Aliases = []string{"home-pc"}
	restrictedOrgName := personal("restrictedorgbox")
	p := FromRegistry([]model.RegistryHost{personal("node-1"), tps, emp, work, restrictedOrg, none, alias, restrictedOrgName})
	for _, tc := range []struct {
		host model.Host
		code string
	}{
		{model.Host{Hid: "home-pc"}, "compiled-in"},
		{model.Host{Hid: "z", SSHAlias: "laptop-1"}, "compiled-in"},
		{model.Host{Hid: "x-RestrictedOrg-1"}, "restricted-org"},
		{model.Host{Hid: "restrictedorgbox"}, "restricted-org"},
		{model.Host{Hid: "node-7"}, "compiled-in"}, // registry alias hits a compiled-in name
		{model.Host{Hid: "fenced-host-1"}, "third-party-shared"},
		{model.Host{Hid: "corp1"}, "employer-managed"},
		{model.Host{Hid: "n1"}, "owner-class-missing"},
		{model.Host{Hid: "w1"}, "scope-work"},
		{model.Host{Hid: "c1"}, "restricted-org-content"},
		{model.Host{Hid: "unlisted"}, "no-registry-row"},
	} {
		r, ok := p.Reason(tc.host)
		if !ok || r.Code != tc.code || r.Text == "" {
			t.Errorf("Reason(%s) = %+v,%v; want code %q with text", tc.host.Hid, r, ok, tc.code)
		}
		if txt, cok := p.Check(tc.host); !cok || txt != r.Text {
			t.Errorf("Check(%s) = %q,%v disagrees with Reason text %q", tc.host.Hid, txt, cok, r.Text)
		}
	}
	// A host with two rules keeps the primary code and both texts.
	both := personal("both")
	both.OwnerClass = "third-party-shared"
	both.Scope = "work"
	r, ok := FromRegistry([]model.RegistryHost{both}).Reason(model.Host{Hid: "both"})
	if !ok || r.Code != "third-party-shared" || !strings.Contains(r.Text, "scope work") {
		t.Errorf("two-rule Reason = %+v,%v", r, ok)
	}
	// Control: not excluded means no reason at all.
	if r, ok := p.Reason(model.Host{Hid: "node-1"}); ok || r != (Reason{}) {
		t.Errorf("node-1 Reason = %+v,%v; want none", r, ok)
	}
	// Zero policy: compiled-in rules only, and an unlisted host has no reason.
	var z Policy
	if r, ok := z.Reason(model.Host{Hid: "laptop-1"}); !ok || r.Code != "compiled-in" {
		t.Errorf("zero policy laptop-1 = %+v,%v", r, ok)
	}
	if _, ok := z.Reason(model.Host{Hid: "unlisted"}); ok {
		t.Error("zero policy excluded an unlisted host")
	}
}
