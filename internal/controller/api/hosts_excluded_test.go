package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// The fleet-mesh relays refuse a /v1/hosts row that lacks
// `excluded`, so an omitted or null field would cut off every peer at once.
// These tests pin it as a present JSON bool on every row: a registered host,
// a host the registry has never seen (added at runtime, or an unregistered
// tailnet node), and a controller running with no registry policy at all.

func TestHostsExcludedAlwaysABool(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy exclude.Policy
		want   map[string]bool
	}{
		{"registry policy", exclusionWithAlias(), map[string]bool{
			"node-2":        false, // registered, personal
			"home-pc":       true,  // compiled-in rule
			"node-9-new":    true,  // no registry row: owner unknown
			"100-64-0-77":   true,  // unregistered tailnet node
			"node-7":        true,  // registry alias rule (alias laptop-1)
			"studio-host-6": false, // alias workstation-beta, fleet-standard since 2026-11-11
		}},
		{"no registry policy", exclude.Policy{}, map[string]bool{
			"node-2":      false,
			"home-pc":     true,
			"node-9-new":  false,
			"100-64-0-77": false,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			r.srv.Exclude = tc.policy
			r.store.snaps = nil
			for hid := range tc.want {
				r.store.snaps = append(r.store.snaps, model.HostSnapshot{Host: model.Host{
					Hid: hid, RegistryName: hid, SSHAlias: hid, Tag: model.TagAgentHost, State: model.HostActive,
				}})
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
			if len(doc.Hosts) != len(tc.want) {
				t.Fatalf("got %d rows, want %d", len(doc.Hosts), len(tc.want))
			}
			for _, row := range doc.Hosts {
				var hid string
				_ = json.Unmarshal(row["hid"], &hid)
				raw, ok := row["excluded"]
				if !ok {
					t.Errorf("%s: row has no excluded field", hid)
					continue
				}
				var ex bool
				if s := string(raw); s != "true" && s != "false" {
					t.Errorf("%s: excluded = %s, want a JSON bool", hid, s)
					continue
				}
				_ = json.Unmarshal(raw, &ex)
				if ex != tc.want[hid] {
					t.Errorf("%s: excluded = %v, want %v", hid, ex, tc.want[hid])
				}
				_, hasReason := row["excluded_reason"]
				if ex != hasReason {
					t.Errorf("%s: excluded %v but excluded_reason present %v", hid, ex, hasReason)
				}
			}
		})
	}
}

// TestHostViewExcludedTagHasNoOmitempty: a refactor that adds omitempty would
// drop `excluded:false` rows silently, which the relay reads as fail closed.
func TestHostViewExcludedTagHasNoOmitempty(t *testing.T) {
	f, ok := reflect.TypeOf(hostView{}).FieldByName("Excluded")
	if !ok {
		t.Fatal("hostView has no Excluded field")
	}
	if tag := f.Tag.Get("json"); tag != "excluded" || strings.Contains(tag, "omitempty") || f.Type.Kind() != reflect.Bool {
		t.Fatalf("hostView.Excluded json tag %q kind %s; want exactly \"excluded\" on a bool", tag, f.Type.Kind())
	}
}
