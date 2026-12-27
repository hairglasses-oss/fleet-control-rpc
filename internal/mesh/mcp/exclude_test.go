package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// Peer is what fleet_send_message, fleet_handoff, fleet_list_agents and
// `fleet-mesh send` resolve through: an placement-exclusion excluded host is refused even when
// it is a config peers key, which bypasses the controller lookup.
func TestPeerRefusesM02ExcludedHosts(t *testing.T) {
	fcp := fakeHosts(t,
		map[string]any{"excluded": false, "hid": "node-2", "registry_name": "studio-host-2", "magicdns": nil, "tailnet_ip": nil},
		map[string]any{"excluded": true, "excluded_reason": "excluded: workstation-beta (excluded host)", "hid": "node-6", "registry_name": "workstation-beta", "magicdns": nil, "tailnet_ip": "198.51.100.108"},
	)
	cfg := relay.Config{
		Host: "studio-host", Listen: "198.51.100.1:7420", FCPURL: fcp,
		Peers: map[string]string{"studio-host-2": "198.51.100.69:7420", "laptop-2": "198.51.100.9:7420"},
	}
	m := &Mesh{Cfg: cfg}
	for _, host := range []string{"laptop-2", "home-pc", "node-6", "workstation-beta", "restricted-org-box"} {
		if _, _, err := m.Peer(context.Background(), host); !errors.Is(err, relay.ErrExcludedHost) {
			t.Errorf("Peer(%q) err = %v, want ErrExcludedHost", host, err)
		}
	}
	for _, host := range []string{"studio-host-2", "node-2"} {
		canon, addr, err := m.Peer(context.Background(), host)
		if err != nil || canon != "studio-host-2" || addr != "198.51.100.69:7420" {
			t.Fatalf("Peer(%q) = %q %q %v, want studio-host-2 via config peers", host, canon, addr, err)
		}
	}
}

// The MCP config peers fast path honors a registry exclusion from the directory
// answer this process already holds, and every placement-exclusion refusal goes to Journal as
// one deliver/refused_excluded line (via=mcp).
func TestPeerRegistryVerdictAndJournal(t *testing.T) {
	fcp := fakeHosts(t,
		map[string]any{"excluded": false, "hid": "node-2", "registry_name": "studio-host-2", "magicdns": nil, "tailnet_ip": "fd7a:115c:a1e0::69"},
		map[string]any{"excluded": true, "excluded_reason": "excluded: owner_class third-party-shared", "hid": "fenced-host-1", "registry_name": "fenced-host-1", "magicdns": nil, "tailnet_ip": "198.51.100.20"},
	)
	var lines []string
	m := &Mesh{
		Cfg:         relay.Config{Host: "studio-host", Listen: "198.51.100.1:7420", FCPURL: fcp, Peers: map[string]string{"fenced-host-1": "198.51.100.20:7420"}},
		SelfSession: "self-1",
		Journal:     func(line string) { lines = append(lines, line) },
	}
	// nothing cached yet: the configured address is used, no line written
	if _, addr, err := m.Peer(context.Background(), "fenced-host-1"); err != nil || addr != "198.51.100.20:7420" {
		t.Fatalf("fenced-host-1 before any directory answer: %q %v", addr, err)
	}
	if _, _, err := m.Peer(context.Background(), "node-2"); err != nil { // warms the directory cache
		t.Fatalf("node-2: %v", err)
	}
	if _, _, err := m.Peer(context.Background(), "fenced-host-1"); !errors.Is(err, relay.ErrExcludedHost) || !strings.Contains(err.Error(), "third-party-shared") {
		t.Fatalf("fenced-host-1 with a cached excluded:true: %v", err)
	}
	if _, _, err := m.Peer(context.Background(), "laptop-2"); !errors.Is(err, relay.ErrExcludedHost) {
		t.Fatalf("laptop-2: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("journal lines = %d, want 2 (fenced-host-1, laptop-2): %q", len(lines), lines)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &rec); err != nil {
		t.Fatalf("journal line %q: %v", lines[1], err)
	}
	for k, want := range map[string]string{"event": "deliver", "verdict": "refused_excluded", "from_host": "studio-host", "from_session": "self-1", "to_host": "laptop-2", "via": "mcp"} {
		if rec[k] != want {
			t.Errorf("journal %s = %v, want %q", k, rec[k], want)
		}
	}
}
