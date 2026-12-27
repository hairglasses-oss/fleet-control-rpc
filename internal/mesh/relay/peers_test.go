package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// dirServer serves a mutable /v1/hosts document; down makes it answer 503.
type dirServer struct {
	srv   *httptest.Server
	gets  atomic.Int32
	mu    sync.Mutex
	body  string
	down  bool
	code  int
	clock time.Time
}

func newDirServer(t *testing.T, body string) *dirServer {
	t.Helper()
	d := &dirServer{body: body}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		d.gets.Add(1)
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"FCP_MULTIHOST is not enabled"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(d.body))
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *dirServer) setDown(v bool) { d.mu.Lock(); d.down = v; d.mu.Unlock() }

const twoHosts = `{"schema":"fleet.hosts.v1","hosts":[
 {"excluded":false,"hid":"node-1","registry_name":"studio-host","magicdns":"studio-host.example.invalid","tailnet_ip":"fd7a:115c:a1e0::10"},
 {"excluded":false,"hid":"node-2","registry_name":"studio-host-2","magicdns":"studio-host-2.example.invalid","tailnet_ip":"fd7a:115c:a1e0::69"}]}`

func resolverFor(t *testing.T, d *dirServer, static map[string]string) (*PeerResolver, *time.Time) {
	t.Helper()
	cfg := Config{Host: "studio-host", Listen: "[fd7a:115c:a1e0::10]:7420", FCPURL: d.srv.URL, Peers: static, PeerTTL: Duration(time.Minute)}
	p := NewPeerResolver(cfg, nil)
	clock := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return clock }
	return p, &clock
}

func TestResolveMatchesHidRegistryNameAndMagicDNSLabel(t *testing.T) {
	d := newDirServer(t, twoHosts)
	p, _ := resolverFor(t, d, nil)
	for _, name := range []string{"node-2", "studio-host-2", "STUDIO-HOST-2"} {
		addr, src, err := p.Resolve(context.Background(), name)
		if err != nil || addr != "[fd7a:115c:a1e0::69]:7420" {
			t.Fatalf("%s -> %q %v, want [fd7a:115c:a1e0::69]:7420", name, addr, err)
		}
		if src != SourceController && src != SourceControllerCache {
			t.Fatalf("%s source = %q", name, src)
		}
	}
	// "studio-host" is node-1's registry name and a prefix of node-2's; it must be node-1, never node-2.
	if addr, _, err := p.Resolve(context.Background(), "studio-host"); err != nil || addr != "[fd7a:115c:a1e0::10]:7420" {
		t.Fatalf("studio-host -> %q %v, want node-1", addr, err)
	}
}

func TestResolveCachesWithinTTLAndRefetchesAfter(t *testing.T) {
	d := newDirServer(t, twoHosts)
	p, clock := resolverFor(t, d, nil)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, _, err := p.Resolve(ctx, "node-2"); err != nil {
			t.Fatal(err)
		}
	}
	if g := d.gets.Load(); g != 1 {
		t.Fatalf("%d fetches inside the TTL, want 1", g)
	}
	*clock = clock.Add(61 * time.Second)
	if _, src, err := p.Resolve(ctx, "node-2"); err != nil || src != SourceController {
		t.Fatalf("after TTL: src=%q err=%v, want a fresh controller answer", src, err)
	}
	if g := d.gets.Load(); g != 2 {
		t.Fatalf("%d fetches after the TTL, want 2", g)
	}
}

// A controller outage inside the stale grace serves the cached address; past
// it the lookup fails instead of trusting an old answer.
func TestResolveStaleGraceIsBounded(t *testing.T) {
	d := newDirServer(t, twoHosts)
	p, clock := resolverFor(t, d, nil)
	ctx := context.Background()
	if _, _, err := p.Resolve(ctx, "node-2"); err != nil {
		t.Fatal(err)
	}
	d.setDown(true)
	*clock = clock.Add(2 * time.Minute) // past TTL, inside TTL+grace
	addr, src, err := p.Resolve(ctx, "node-2")
	if err != nil || addr != "[fd7a:115c:a1e0::69]:7420" || src != SourceControllerCache {
		t.Fatalf("inside grace: %q %q %v, want cached node-2", addr, src, err)
	}
	*clock = clock.Add(10 * time.Minute) // past TTL+grace
	if addr, _, err := p.Resolve(ctx, "node-2"); err == nil {
		t.Fatalf("past the grace window resolved to %q, want an error", addr)
	}
}

func TestResolveRefusesUnsafeOrUnknown(t *testing.T) {
	cases := []struct {
		name, doc, peer, want string
	}{
		{"unknown host", twoHosts, "node-9", "no such host"},
		{"no tailnet ip", `{"schema":"fleet.hosts.v1","hosts":[{"excluded":false,"hid":"node-3","registry_name":"studio-host-3"}]}`, "node-3", "no tailnet_ip"},
		{"lan address", `{"schema":"fleet.hosts.v1","hosts":[{"excluded":false,"hid":"node-3","registry_name":"studio-host-3","tailnet_ip":"198.51.100.5"}]}`, "node-3", "not a tailnet address"},
		{"loopback without dev_loopback", `{"schema":"fleet.hosts.v1","hosts":[{"excluded":false,"hid":"node-3","registry_name":"studio-host-3","tailnet_ip":"127.0.0.1"}]}`, "node-3", "not a tailnet address"},
		{"garbage ip", `{"schema":"fleet.hosts.v1","hosts":[{"excluded":false,"hid":"node-3","registry_name":"studio-host-3","tailnet_ip":"nope"}]}`, "node-3", "does not parse"},
		{"ambiguous", `{"schema":"fleet.hosts.v1","hosts":[{"excluded":false,"hid":"a","registry_name":"twin","tailnet_ip":"fd7a:115c:a1e0::1"},{"excluded":false,"hid":"b","registry_name":"twin","tailnet_ip":"fd7a:115c:a1e0::2"}]}`, "twin", "ambiguous"},
		{"wrong schema", `{"schema":"fleet.other.v9","hosts":[]}`, "node-1", "want fleet.hosts.v1"},
		{"not json", `<html>`, "node-1", "not a hosts document"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newDirServer(t, tc.doc)
			p, _ := resolverFor(t, d, nil)
			addr, _, err := p.Resolve(context.Background(), tc.peer)
			if err == nil {
				t.Fatalf("resolved to %q, want an error containing %q", addr, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.peer) {
				t.Fatalf("error %q should name the peer and contain %q", err, tc.want)
			}
		})
	}
}

func TestResolveNon2xxAndUnsetFCPURL(t *testing.T) {
	d := newDirServer(t, twoHosts)
	d.setDown(true)
	p, _ := resolverFor(t, d, nil)
	if _, _, err := p.Resolve(context.Background(), "node-2"); err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "FCP_MULTIHOST") {
		t.Fatalf("503 should surface with the controller's reason, got %v", err)
	}
	none := NewPeerResolver(Config{Host: "h", Listen: "[fd7a:115c:a1e0::1]:7420"}, nil)
	if _, _, err := none.Resolve(context.Background(), "node-2"); err == nil || !strings.Contains(err.Error(), "fcp_url is unset") {
		t.Fatalf("unset fcp_url: %v", err)
	}
	if _, _, err := none.Resolve(context.Background(), ""); err == nil {
		t.Fatal("empty name resolved")
	}
}

func TestResolveStaticWinsAndSkipsController(t *testing.T) {
	d := newDirServer(t, twoHosts)
	p, _ := resolverFor(t, d, map[string]string{"node-2": "198.51.100.7:9999"})
	addr, src, err := p.Resolve(context.Background(), "node-2")
	if err != nil || addr != "198.51.100.7:9999" || src != SourceStatic || d.gets.Load() != 0 {
		t.Fatalf("addr=%q src=%q err=%v gets=%d, want static override with no controller call", addr, src, err, d.gets.Load())
	}
}

func TestConfigPeerTTLParses(t *testing.T) {
	var c Config
	if err := json.Unmarshal([]byte(`{"peer_ttl":"90s"}`), &c); err != nil || time.Duration(c.PeerTTL) != 90*time.Second {
		t.Fatalf("peer_ttl = %v err=%v", time.Duration(c.PeerTTL), err)
	}
}

func TestResolveAndCanonicalStaticFleetAliasesViaControllerWithoutTailnetIP(t *testing.T) {
	doc := `{"schema":"fleet.hosts.v1","hosts":[
 {"excluded":false,"hid":"node-5","registry_name":"studio-host-5","tailnet_ip":null},
 {"excluded":false,"hid":"node-6","registry_name":"studio-host-6","tailnet_ip":null}]}`
	d := newDirServer(t, doc)
	p := NewPeerResolver(Config{
		Host:        "studio-host",
		Listen:      "[::1]:7420",
		FCPURL:      d.srv.URL,
		DevLoopback: true,
		Peers: map[string]string{
			"studio-host-5": "[::1]:7425",
			"studio-host-6": "[::1]:7426",
		},
	}, nil)
	ctx := context.Background()
	cases := []struct {
		query string
		canon string
		addr  string
	}{
		{"workstation-alpha", "studio-host-5", "[::1]:7425"},
		{"node-5", "studio-host-5", "[::1]:7425"},
		{"workstation-beta", "studio-host-6", "[::1]:7426"},
		{"node-6", "studio-host-6", "[::1]:7426"},
	}
	for _, tc := range cases {
		addr, src, err := p.Resolve(ctx, tc.query)
		if err != nil || addr != tc.addr || src != SourceStatic {
			t.Fatalf("Resolve(%q) = %q, %q, %v; want %q, %q, nil", tc.query, addr, src, err, tc.addr, SourceStatic)
		}
		canon, _, err := p.Canonical(ctx, tc.query)
		if err != nil || canon != tc.canon {
			t.Fatalf("Canonical(%q) = %q, %v; want %q, nil", tc.query, canon, err, tc.canon)
		}
	}
}
