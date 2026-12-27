package relay

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The controller publishes registry aliases on /v1/hosts. A host re-provisioned
// under a new name (studio-host-6, formerly workstation-beta) must resolve by its old
// name again, while every placement-exclusion refusal still holds on the alias path.
const aliasHosts = `{"schema":"fleet.hosts.v1","hosts":[
 {"excluded":false,"hid":"node-6","registry_name":"studio-host-6","magicdns":"studio-host-6.example.invalid","tailnet_ip":"fd7a:115c:a1e0::6","aliases":["workstation-beta"]},
 {"excluded":false,"hid":"node-2","registry_name":"studio-host-2","tailnet_ip":"fd7a:115c:a1e0::2","aliases":["shared-name"]},
 {"excluded":false,"hid":"node-3","registry_name":"studio-host-3","tailnet_ip":"fd7a:115c:a1e0::3","aliases":["shared-name"]},
 {"excluded":false,"hid":"node-4","registry_name":"studio-host-4","tailnet_ip":"fd7a:115c:a1e0::4","aliases":["laptop-1"]},
 {"excluded":true,"excluded_reason":"excluded: owner_class teammate","hid":"node-9","registry_name":"partner-box","tailnet_ip":"fd7a:115c:a1e0::9","aliases":["old-partner"]}]}`

func TestAliasResolvesToRegistryHost(t *testing.T) {
	d := newDirServer(t, aliasHosts)
	p, _ := resolverFor(t, d, nil)
	for _, name := range []string{"workstation-beta", "WORKSTATION-BETA", " workstation-beta "} {
		addr, _, err := p.Resolve(context.Background(), strings.TrimSpace(name))
		if err != nil || addr != "[fd7a:115c:a1e0::6]:7420" {
			t.Errorf("Resolve(%q) = %q %v, want [fd7a:115c:a1e0::6]:7420", name, addr, err)
		}
	}
	if c, _, err := p.Canonical(context.Background(), "workstation-beta"); err != nil || c != "studio-host-6" {
		t.Fatalf("Canonical(workstation-beta) = %q %v, want studio-host-6", c, err)
	}
	if hid, err := p.HID(context.Background(), "workstation-beta"); err != nil || hid != "node-6" {
		t.Fatalf("HID(workstation-beta) = %q %v, want node-6", hid, err)
	}
	// control: the host's own names still resolve
	if addr, _, err := p.Resolve(context.Background(), "studio-host-6"); err != nil || addr != "[fd7a:115c:a1e0::6]:7420" {
		t.Fatalf("Resolve(studio-host-6) = %q %v", addr, err)
	}
}

func TestAliasNeverGuesses(t *testing.T) {
	d := newDirServer(t, aliasHosts)
	p, _ := resolverFor(t, d, nil)
	// an alias two hosts carry resolves to neither
	if _, _, err := p.Resolve(context.Background(), "shared-name"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("Resolve(shared-name) err = %v, want ambiguous", err)
	}
	// an unknown name is still unknown
	if _, _, err := p.Resolve(context.Background(), "no-such-alias"); err == nil || !strings.Contains(err.Error(), "no such host") {
		t.Fatalf("Resolve(no-such-alias) err = %v, want no such host", err)
	}
}

func TestAliasKeepsM02Refusals(t *testing.T) {
	d := newDirServer(t, aliasHosts)
	p, _ := resolverFor(t, d, nil)
	cases := []struct{ name, why string }{
		// a row whose alias is a compiled-in excluded name is refused by any of its
		// names, even with excluded:false from the controller
		{"studio-host-4", "excluded: laptop-1"},
		{"node-4", "excluded: laptop-1"},
		// the controller's registry verdict follows the row onto its alias
		{"old-partner", "owner_class teammate"},
		// the compiled-in names themselves still refuse before any lookup
		{"laptop-1", "excluded: laptop-1"},
		{"home-pc", "excluded: home-pc"},
		{"laptop-2", "excluded: laptop-2"},
	}
	for _, c := range cases {
		if _, _, err := p.Resolve(context.Background(), c.name); !errors.Is(err, ErrExcludedHost) || !strings.Contains(err.Error(), c.why) {
			t.Errorf("Resolve(%q) err = %v, want ErrExcludedHost with %q", c.name, err, c.why)
		}
		if _, _, err := p.Canonical(context.Background(), c.name); !errors.Is(err, ErrExcludedHost) || !strings.Contains(err.Error(), c.why) {
			t.Errorf("Canonical(%q) err = %v, want ErrExcludedHost with %q", c.name, err, c.why)
		}
	}
}

// A config peers entry named by an alias of an excluded:true row is refused once
// the directory is cached, the same as one named by hid or registry_name.
func TestConfigPeerAliasHonorsCachedVerdict(t *testing.T) {
	d := newDirServer(t, aliasHosts)
	p, _ := resolverFor(t, d, map[string]string{"old-partner": "[fd7a:115c:a1e0::9]:7420"})
	if _, _, err := p.Resolve(context.Background(), "node-2"); err != nil { // warm the cache
		t.Fatalf("node-2: %v", err)
	}
	if _, _, err := p.Resolve(context.Background(), "old-partner"); !errors.Is(err, ErrExcludedHost) {
		t.Fatalf("Resolve(old-partner) err = %v, want ErrExcludedHost", err)
	}
	if err := p.CachedRefusal("old-partner"); !errors.Is(err, ErrExcludedHost) {
		t.Fatalf("CachedRefusal(old-partner) = %v, want ErrExcludedHost", err)
	}
}

func TestResolveUsesStaticAliasWhenControllerHasNoTailnetIP(t *testing.T) {
	doc := `{"schema":"fleet.hosts.v1","hosts":[
 {"excluded":false,"hid":"studio-host-5","registry_name":"studio-host-5","tailnet_ip":null,"aliases":["node-5","workstation-alpha"]},
 {"excluded":true,"excluded_reason":"excluded: owner_class teammate","hid":"node-9","registry_name":"partner-box","tailnet_ip":null,"aliases":["old-partner"]}]}`
	d := newDirServer(t, doc)
	p, _ := resolverFor(t, d, map[string]string{
		"studio-host-5": "198.51.100.127:7420",
		"old-partner":   "198.51.100.9:7420",
	})
	addr, src, err := p.Resolve(context.Background(), "workstation-alpha")
	if err != nil || addr != "198.51.100.127:7420" || src != SourceStatic {
		t.Fatalf("Resolve(workstation-alpha) = %q %q %v, want 198.51.100.127:7420 static", addr, src, err)
	}
	if _, _, err := p.Resolve(context.Background(), "partner-box"); !errors.Is(err, ErrExcludedHost) {
		t.Fatalf("Resolve(partner-box) err = %v, want ErrExcludedHost", err)
	}

	conflict, _ := resolverFor(t, d, map[string]string{
		"studio-host-5": "198.51.100.127:7420",
		"STUDIO-HOST-5": "198.51.100.128:7420",
	})
	if _, _, err := conflict.Resolve(context.Background(), "workstation-alpha"); err == nil || !strings.Contains(err.Error(), "ambiguous static entries") {
		t.Fatalf("conflicting static aliases err = %v, want ambiguous static entries", err)
	}
}

func TestCanonicalFleetHostAliasesWithoutControllerAliasList(t *testing.T) {
	doc := `{"schema":"fleet.hosts.v1","hosts":[
 {"excluded":false,"hid":"node-5","registry_name":"studio-host-5","tailnet_ip":"::1"},
 {"excluded":false,"hid":"node-6","registry_name":"studio-host-6","tailnet_ip":"::1"}]}`
	d := newDirServer(t, doc)
	cfg := Config{Host: "studio-host", Listen: "[::1]:7420", FCPURL: d.srv.URL, DevLoopback: true, PeerTTL: Duration(60000000000)}
	p := NewPeerResolver(cfg, nil)
	for _, tc := range []struct {
		query, wantCanon, wantHID string
	}{
		{"workstation-alpha", "studio-host-5", "node-5"},
		{"WORKSTATION-ALPHA", "studio-host-5", "node-5"},
		{"node-5", "studio-host-5", "node-5"},
		{"studio-host-5", "studio-host-5", "node-5"},
		{"workstation-beta", "studio-host-6", "node-6"},
		{"node-6", "studio-host-6", "node-6"},
	} {
		addr, _, err := p.Resolve(context.Background(), tc.query)
		if err != nil || addr != "[::1]:7420" {
			t.Fatalf("Resolve(%q) = %q %v, want [::1]:7420", tc.query, addr, err)
		}
		canon, _, err := p.Canonical(context.Background(), tc.query)
		if err != nil || canon != tc.wantCanon {
			t.Fatalf("Canonical(%q) = %q %v, want %q", tc.query, canon, err, tc.wantCanon)
		}
		hid, err := p.HID(context.Background(), tc.query)
		if err != nil || hid != tc.wantHID {
			t.Fatalf("HID(%q) = %q %v, want %q", tc.query, hid, err, tc.wantHID)
		}
	}
}

func TestSupersededNoRegistryRowAliasShadowIgnored(t *testing.T) {
	const ulaNode5 = "fd7a:115c:a1e0::5"
	const ulaOrphan = "fd7a:115c:a1e0::99"
	doc := `{"schema":"fleet.hosts.v1","hosts":[
 {"excluded":false,"hid":"studio-host-5","registry_name":"studio-host-5","tailnet_ip":"` + ulaNode5 + `","aliases":["node-5","workstation-alpha"]},
 {"excluded":true,"excluded_code":"no-registry-row","excluded_reason":"excluded: not in registry/hosts.yaml","hid":"workstation-alpha","registry_name":"workstation-alpha","tailnet_ip":"` + ulaOrphan + `"},
 {"excluded":true,"excluded_code":"no-registry-row","excluded_reason":"excluded: not in registry/hosts.yaml","hid":"unregistered-box","registry_name":"unregistered-box","tailnet_ip":"` + ulaOrphan + `"}]}`
	d := newDirServer(t, doc)
	p, _ := resolverFor(t, d, nil)
	wantAddr := "[" + ulaNode5 + "]:7420"
	for _, q := range []string{"studio-host-5", "node-5", "workstation-alpha", "WORKSTATION-ALPHA"} {
		addr, _, err := p.Resolve(context.Background(), q)
		if err != nil || addr != wantAddr {
			t.Fatalf("Resolve(%q) = %q %v, want %s", q, addr, err, wantAddr)
		}
		if err := p.CachedRefusal(q); err != nil {
			t.Fatalf("CachedRefusal(%q) = %v, want nil", q, err)
		}
	}
	if _, _, err := p.Resolve(context.Background(), "unregistered-box"); !errors.Is(err, ErrExcludedHost) {
		t.Fatalf("Resolve(unregistered-box) = %v, want ErrExcludedHost", err)
	}
}
