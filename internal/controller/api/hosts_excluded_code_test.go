package api

import (
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// excluded_code is the stable code of the rule behind excluded_reason, on both
// /v1/hosts and /v1/fleet. It is present exactly when the host is excluded,
// excluded_reason stays the human text string (the mesh relays decode it as a
// string), and the set of excluded hosts does not change.

func codeRegistry() exclude.Policy {
	row := func(hid, owner, scope string, content ...string) model.RegistryHost {
		return model.RegistryHost{Hid: hid, RegistryName: hid, SSHAlias: hid, OwnerClass: owner, Scope: scope, ContentClasses: content}
	}
	return exclude.FromRegistry([]model.RegistryHost{
		row("node-2", "personal", "personal"),
		row("fenced-host-1", "third-party-shared", "personal"),
		row("corp1", "employer-managed", "personal"),
		row("w1", "personal", "work"),
		row("c1", "personal", "personal", "restricted-org"),
		row("home-pc", "personal", "personal"),
	})
}

func TestExcludedCodeOnHostsAndFleet(t *testing.T) {
	want := map[string]string{ // hid -> code; "" means not excluded
		"node-2":           "",
		"fenced-host-1":    "third-party-shared",
		"corp1":            "employer-managed",
		"w1":               "scope-work",
		"c1":               "restricted-org-content",
		"home-pc":          "compiled-in",
		"restrictedorgbox": "restricted-org",
		"node-9-new":       "no-registry-row",
	}
	for _, route := range []string{"/v1/hosts", "/v1/fleet"} {
		t.Run(route, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			r.srv.Exclude = codeRegistry()
			r.store.snaps = nil
			for hid := range want {
				r.store.snaps = append(r.store.snaps, model.HostSnapshot{Host: model.Host{
					Hid: hid, RegistryName: hid, SSHAlias: hid, Tag: model.TagAgentHost, State: model.HostActive,
				}})
			}
			doc := getDoc(t, r, route, addrNode2, 200)
			rows, _ := doc["hosts"].([]any)
			if len(rows) != len(want) {
				t.Fatalf("%d rows, want %d", len(rows), len(want))
			}
			for _, x := range rows {
				row := x.(map[string]any)
				hid := row["hid"].(string)
				code, hasCode := row["excluded_code"]
				text, hasText := row["excluded_reason"]
				if want[hid] == "" {
					if row["excluded"] != false || hasCode || hasText {
						t.Errorf("%s: %v code %v text %v; want not excluded, no code, no reason", hid, row["excluded"], code, text)
					}
					continue
				}
				if row["excluded"] != true || !hasCode || code != want[hid] {
					t.Errorf("%s: excluded %v code %v; want true, %q", hid, row["excluded"], code, want[hid])
				}
				if s, ok := text.(string); !ok || s == "" {
					t.Errorf("%s: excluded_reason %v must stay a non-empty string", hid, text)
				}
			}
		})
	}
}

// TestExcludedCodeAgreesWithPolicy: the code on the wire is the policy Reason,
// so a rule edit in exclude cannot drift from what the routes print.
func TestExcludedCodeAgreesWithPolicy(t *testing.T) {
	p := codeRegistry()
	r := newRig(t, &fakeLauncher{})
	r.srv.Exclude = p
	h := model.Host{Hid: "fenced-host-1", RegistryName: "fenced-host-1", SSHAlias: "fenced-host-1", Tag: model.TagAgentHost, State: model.HostActive}
	r.store.snaps = []model.HostSnapshot{{Host: h}}
	rsn, ok := p.Reason(h)
	if !ok {
		t.Fatal("policy did not exclude fenced-host-1")
	}
	rows := getDoc(t, r, "/v1/hosts", addrNode2, 200)["hosts"].([]any)
	row := rows[0].(map[string]any)
	if row["excluded_code"] != rsn.Code || row["excluded_reason"] != rsn.Text {
		t.Errorf("row %v/%v, policy %+v", row["excluded_code"], row["excluded_reason"], rsn)
	}
}
