package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCanonicalPeerName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"schema": "fleet.hosts.v1", "hosts": []map[string]any{
			{"excluded": false, "hid": "node-2", "registry_name": "studio-host-2"},
			{"excluded": false, "hid": "node-5", "registry_name": "", "magicdns": "box-5.example.invalid"},
			{"excluded": false, "hid": "node-6"},
			{"excluded": false, "hid": "dupa", "registry_name": "twin"},
			{"excluded": false, "hid": "dupb", "registry_name": "twin"},
		}})
	}))
	defer srv.Close()
	p := NewPeerResolver(Config{Listen: "198.51.100.1:7420", FCPURL: srv.URL, Peers: map[string]string{"studio-host": "198.51.100.1:7420"}}, nil)
	ctx := context.Background()
	for _, c := range []struct{ in, want, src string }{
		{"studio-host", "studio-host", string(SourceStatic)},
		{"node-2", "studio-host-2", ""},
		{"NODE-2", "studio-host-2", ""},
		{"studio-host-2", "studio-host-2", ""},
		{"node-5", "box-5", ""},
		{"box-5", "box-5", ""},
		{"node-6", "node-6", ""},
	} {
		got, src, err := p.Canonical(ctx, c.in)
		if err != nil || got != c.want {
			t.Fatalf("Canonical(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
		if c.src != "" && string(src) != c.src {
			t.Fatalf("Canonical(%q) source %q, want %q", c.in, src, c.src)
		}
	}
	for _, c := range []struct{ in, want string }{
		{"", "empty"},
		{"nope", "no such host"},
		{"twin", "ambiguous"},
	} {
		if _, _, err := p.Canonical(ctx, c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("Canonical(%q) err %v, want %q", c.in, err, c.want)
		}
	}
	if _, _, err := NewPeerResolver(Config{Listen: "198.51.100.1:7420"}, nil).Canonical(ctx, "node-2"); err == nil || !strings.Contains(err.Error(), "fcp_url is unset") {
		t.Fatalf("no controller: %v", err)
	}
}
