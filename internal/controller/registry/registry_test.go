package registry

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hosts.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadExcerpt(t *testing.T) {
	got, err := Load(filepath.Join("testdata", "hosts3.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	want := []model.RegistryHost{
		{Hid: "node-1", RegistryName: "studio-host", SSHAlias: "node-1", Platform: "Linux", Aliases: []string{"studio-host"}},
		{Hid: "node-2", RegistryName: "studio-host-2", SSHAlias: "node-2", Platform: "Linux"},
		{Hid: "laptop-1", RegistryName: "laptop-1", SSHAlias: "laptop-1", Platform: "Darwin"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d hosts, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("host %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestSSHAliasDiffersFromHid(t *testing.T) {
	got, err := Load(write(t, "version: 1\nhosts:\n  - hid: node-9\n    registry_name: studio-host-9\n    platform: Linux\n    ssh: studio-host-9\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Hid != "node-9" || got[0].SSHAlias != "studio-host-9" {
		t.Fatalf("got %+v, want hid node-9 with SSHAlias studio-host-9", got)
	}
}

func TestLoadAssociateTierAndAliases(t *testing.T) {
	body := "version: 1\nhosts:\n" +
		"  - hid: owner-dev-1\n    registry_name: owner-wsl-1\n    person: associate\n    tier: associate\n    owner_class: third-party-shared\n    scope: studio\n    transports: [peer-mail, ssh]\n" +
		"  - hid: studio-host-5\n    registry_name: studio-host-5\n    aliases: [node-5, workstation-alpha]\n    person: operator\n    owner_class: personal\n    scope: personal\n"
	got, err := Load(write(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Person != "associate" || got[0].Tier != "associate" {
		t.Fatalf("owner-dev-1 row = %+v", got)
	}
	if !reflect.DeepEqual(got[1].Aliases, []string{"node-5", "workstation-alpha"}) {
		t.Fatalf("studio-host-5 aliases = %+v, want [node-5 workstation-alpha]", got[1].Aliases)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name, body, want string
	}{
		{"version2", "version: 2\nhosts: []\n", "unsupported version 2"},
		{"noversion", "hosts: []\n", "unsupported version 0"},
		{"missing hid", "version: 1\nhosts:\n  - hid: a\n    ssh: a\n  - registry_name: x\n    ssh: x\n", "entry 1 has no hid"},
		{"duplicate", "version: 1\nhosts:\n  - hid: a\n  - hid: b\n  - hid: a\n", `duplicate hid "a"`},
		{"malformed", "version: 1\nhosts: [\n", "parse"},
		{"wrong type", "version: 1\nhosts: nope\n", "parse"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(write(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
	if _, err := Load(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("missing file: want error")
	}
}

func TestLoadLiveRegistry(t *testing.T) {
	const live = "testdata/hosts.yaml"
	if _, err := os.Stat(live); err != nil {
		t.Skip("live registry absent")
	}
	got, err := Load(live)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]model.RegistryHost{}
	for _, h := range got {
		by[h.Hid] = h
	}
	for hid, alias := range map[string]string{"node-1": "studio-host", "node-2": "studio-host-2"} {
		if by[hid].SSHAlias != alias {
			t.Errorf("%s SSHAlias = %q, want %q", hid, by[hid].SSHAlias, alias)
		}
	}
	for hid, name := range map[string]string{"node-1": "studio-host", "node-2": "studio-host-2", "node-3": "studio-host-3", "node-4": "studio-host-4"} {
		h, ok := by[hid]
		if !ok {
			t.Errorf("%s missing from live registry", hid)
			continue
		}
		if h.RegistryName != name || h.Platform != "Linux" {
			t.Errorf("%s = %+v, want registry_name %s platform Linux", hid, h, name)
		}
	}
}
