package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestRegistryAliasesIndex(t *testing.T) {
	idx := RegistryAliases([]model.RegistryHost{
		{Hid: "node-6", RegistryName: "studio-host-6", Aliases: []string{" workstation-beta ", "STUDIO-HOST-6", "node-6", "", "mac2", "workstation-beta"}},
		{Hid: "node-2", RegistryName: "studio-host-2"},
	})
	if got, want := idx.For("node-6"), []string{"mac2", "workstation-beta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("node-6 aliases = %v, want %v (own names, blanks and duplicates dropped, sorted)", got, want)
	}
	if got := idx.For("node-2"); got != nil {
		t.Fatalf("node-2 aliases = %v, want nil", got)
	}
	// For hands out a copy: a caller cannot rewrite the index.
	idx.For("node-6")[0] = "mutated"
	if idx.For("node-6")[0] != "mac2" {
		t.Fatal("For returned the index's own slice")
	}
	var nilIdx AliasIndex
	if nilIdx.For("node-6") != nil {
		t.Fatal("nil index must publish no aliases")
	}
}

// /v1/hosts publishes the registry aliases a host answers to, so the relay can
// resolve a host by its former name; a host without aliases carries no key.
func TestHostsPublishesRegistryAliases(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.srv.Aliases = RegistryAliases([]model.RegistryHost{
		{Hid: "node-6", RegistryName: "studio-host-6", Aliases: []string{"workstation-beta"}},
	})
	r.store.snaps = []model.HostSnapshot{
		{Host: model.Host{Hid: "node-6", RegistryName: "studio-host-6", SSHAlias: "studio-host-6", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-2", RegistryName: "studio-host-2", SSHAlias: "studio-host-2", Tag: model.TagAgentHost, State: model.HostActive}},
	}
	w := r.do("GET", "/v1/hosts", addrNode2, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("hosts %d %s", w.Code, w.Body.String())
	}
	var doc struct {
		Hosts []map[string]json.RawMessage `json:"hosts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, row := range doc.Hosts {
		var hid string
		_ = json.Unmarshal(row["hid"], &hid)
		seen[hid] = true
		raw, has := row["aliases"]
		switch hid {
		case "node-6":
			var got []string
			if !has || json.Unmarshal(raw, &got) != nil || !reflect.DeepEqual(got, []string{"workstation-beta"}) {
				t.Errorf("node-6 aliases = %s (present %v), want [\"workstation-beta\"]", raw, has)
			}
		case "node-2":
			if has {
				t.Errorf("node-2 has aliases %s, want the key absent", raw)
			}
		}
	}
	if !seen["node-6"] || !seen["node-2"] {
		t.Fatalf("rows = %v", seen)
	}
}
