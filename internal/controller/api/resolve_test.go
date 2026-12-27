package api

import (
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func resolveRig(t *testing.T) *rig {
	t.Helper()
	r := readFixture(t)
	// node-3 has no registry alias of its own; give two hosts the same alias and a
	// name that is one host's hid and another's registry name.
	r.srv.Aliases = AliasIndex{"node-1": {"old-node-1", "shared"}, "node-3": {"shared"}}
	for i := range r.store.snaps {
		if r.store.snaps[i].Host.Hid == "node-8" {
			r.store.snaps[i].Host.RegistryName = "node-3" // collides with node-3's hid
		}
	}
	return r
}

func getResolve(t *testing.T, r *rig, name string) map[string]any {
	t.Helper()
	return getDoc(t, r, "/v1/resolve?name="+url.QueryEscape(name), addrMobile, 200)
}

func TestResolveTable(t *testing.T) {
	cases := []struct {
		name       string
		match      string
		matchedOn  any // nil = null
		hid        string
		candidates []string
	}{
		{"node-1", "one", "hid", "node-1", nil},
		{"NODE-1", "one", "hid", "node-1", nil},
		{"  node-1  ", "one", "hid", "node-1", nil},
		{"r-node-1", "one", "registry_name", "node-1", nil},
		{"R-NODE-1", "one", "registry_name", "node-1", nil},
		{"node-1-ssh", "one", "ssh_alias", "node-1", nil},
		{"old-node-1", "one", "alias", "node-1", nil},
		{"OLD-NODE-1", "one", "alias", "node-1", nil},
		{"studio-host", "one", "magicdns_label", "node-1", nil},
		{"STUDIO-HOST", "one", "magicdns_label", "node-1", nil},
		// hid is the strongest field: node-3 is a hid and also node-8's registry name
		{"node-3", "one", "hid", "node-3", nil},
		{"r-node-8", "none", nil, "", nil},
		// two hosts share the alias: never guess
		{"shared", "ambiguous", "alias", "", []string{"node-1", "node-3"}},
		{"nobody", "none", nil, "", nil},
		{"tail1234", "none", nil, "", nil},
		{"node-1.example.invalid", "none", nil, "", nil},
	}
	for _, c := range cases {
		r := resolveRig(t)
		doc := getResolve(t, r, c.name)
		if doc["schema"] != "fleet.resolve.v1" || doc["name"] != strings.TrimSpace(c.name) {
			t.Errorf("%q: schema/name %v %v", c.name, doc["schema"], doc["name"])
		}
		if doc["match"] != c.match || doc["matched_on"] != c.matchedOn {
			t.Errorf("%q: match %v on %v, want %s on %v", c.name, doc["match"], doc["matched_on"], c.match, c.matchedOn)
		}
		host, _ := doc["host"].(map[string]any)
		switch {
		case c.hid == "" && doc["host"] != nil:
			t.Errorf("%q: host %v, want null", c.name, doc["host"])
		case c.hid != "" && host["hid"] != c.hid:
			t.Errorf("%q: host %v, want %s", c.name, doc["host"], c.hid)
		}
		var cands []string
		for _, v := range doc["candidates"].([]any) {
			cands = append(cands, v.(string))
		}
		if !reflect.DeepEqual(cands, c.candidates) {
			t.Errorf("%q: candidates %v, want %v", c.name, cands, c.candidates)
		}
	}
}

// TestResolveRegistryNameWhenNoHidMatch: r-node-8's registry name is "node-3", so
// resolving the registry name of a host whose hid differs works on its field.
func TestResolveRegistryNameOnly(t *testing.T) {
	r := readFixture(t)
	for i := range r.store.snaps {
		if r.store.snaps[i].Host.Hid == "node-8" {
			r.store.snaps[i].Host.RegistryName = "workbench"
		}
	}
	doc := getResolve(t, r, "Workbench")
	if doc["match"] != "one" || doc["matched_on"] != "registry_name" || doc["host"].(map[string]any)["hid"] != "node-8" {
		t.Errorf("%v", doc)
	}
}

func TestResolveHostShape(t *testing.T) {
	r := readFixture(t)
	doc := getResolve(t, r, "node-1")
	host := doc["host"].(map[string]any)
	want := map[string]any{
		"hid": "node-1", "registry_name": "r-node-1", "ssh_alias": "node-1-ssh", "aliases": []any{"old-node-1"},
		"tag": "tag:agent-host", "state": model.HostUnverified, "magicdns": "studio-host.example.invalid", "tailnet_ip": "198.51.100.1",
	}
	if !reflect.DeepEqual(host, want) {
		t.Errorf("host %v, want %v", host, want)
	}
	if got := keysOf(doc); !reflect.DeepEqual(got, []string{"candidates", "host", "match", "matched_on", "name", "schema"}) {
		t.Errorf("keys %v", got)
	}
	// a host with no aliases renders an empty array, not null
	r.srv.Aliases = nil
	if a := getResolve(t, r, "node-1")["host"].(map[string]any)["aliases"]; !reflect.DeepEqual(a, []any{}) {
		t.Errorf("aliases %v, want []", a)
	}
}

func TestResolveBadRequests(t *testing.T) {
	long := strings.Repeat("a", 254)
	for _, q := range []string{
		"", "?name=", "?name=%20%20", "?name=node-1&name=node-2", "?name=node-1&x=1", "?x=1", "?name=a%00b", "?name=" + long,
	} {
		r := readFixture(t)
		doc := getDoc(t, r, "/v1/resolve"+q, addrMobile, http.StatusBadRequest)
		if e, _ := doc["error"].(string); e == "" {
			t.Errorf("%q: no error text", q)
		}
	}
}
