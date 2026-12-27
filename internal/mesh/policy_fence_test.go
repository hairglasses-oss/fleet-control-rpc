package mesh

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/hostfence"
)

func fenceEnv(t *testing.T, inline, file string) {
	t.Helper()
	t.Setenv(hostfence.EnvPrefixes, inline)
	t.Setenv(hostfence.EnvPrefixesFile, file)
	hostfence.Reload()
	t.Cleanup(hostfence.Reload)
}

func TestConfiguredPrefixExcludesAtEveryMeshEntryPoint(t *testing.T) {
	f := filepath.Join(t.TempDir(), "prefixes.txt")
	if err := os.WriteFile(f, []byte("ext-fenced\n# end\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fenceEnv(t, "", f)
	for _, host := range []string{"ext-fenced", "ext-fenced-laptop", "EXT-FENCED-1.example.invalid", "ext-fenced-1/sess-9"} {
		if _, role := ClassifyHost(host); role != RoleExcluded {
			t.Fatalf("ClassifyHost(%q) role = %q, want excluded", host, role)
		}
		if IsStudioHost(host) || IsAssociateHost(host) {
			t.Fatalf("%q classified as studio or associate", host)
		}
		dec := EvaluatePolicy(RouteRequest{FromHost: "node-1", ToHost: host, Action: ActionSend})
		if dec.Allowed || dec.ReasonCode != "excluded_host" {
			t.Fatalf("target %q: %+v", host, dec)
		}
		src := EvaluatePolicy(RouteRequest{FromHost: host, ToHost: "node-1", Action: ActionSend})
		if src.Allowed || src.ReasonCode != "excluded_source_host" {
			t.Fatalf("source %q: %+v", host, src)
		}
		if _, _, err := EnforceRoutePolicy(RouteRequest{FromHost: "node-1", ToHost: host, Action: ActionSSH}); err == nil {
			t.Fatalf("EnforceRoutePolicy allowed %q", host)
		}
	}
	if _, role := ClassifyHost("ext-fencedx"); role != RoleUnknown {
		t.Fatalf("a longer name must not match a hyphen-bounded prefix, got %q", role)
	}
	if _, role := ClassifyHost("node-1"); role != RoleStudio {
		t.Fatalf("node-1 role = %q after configuration", role)
	}
}

func TestUnreadableExclusionConfigurationExcludesEveryHost(t *testing.T) {
	fenceEnv(t, "", filepath.Join(t.TempDir(), "absent"))
	for _, host := range []string{"node-1", "studio-host-3", "assoc-consented-wsl", "mystery-box", "owner-wsl-1"} {
		if _, role := ClassifyHost(host); role != RoleExcluded {
			t.Fatalf("ClassifyHost(%q) = %q, want excluded when configuration is unusable", host, role)
		}
		dec := EvaluatePolicy(RouteRequest{FromHost: "node-2", ToHost: host, Action: ActionStatus})
		if dec.Allowed {
			t.Fatalf("%q permitted with unusable configuration: %+v", host, dec)
		}
		if IsStudioHost(host) || IsAssociateHost(host) {
			t.Fatalf("%q still studio or associate", host)
		}
	}
}

func TestMalformedExclusionConfigurationExcludesEveryHost(t *testing.T) {
	fenceEnv(t, "ext-*", "")
	if dec := EvaluatePolicy(RouteRequest{FromHost: "node-2", ToHost: "node-1", Action: ActionSend}); dec.Allowed {
		t.Fatalf("permitted with malformed configuration: %+v", dec)
	}
}

func TestTruncatedExclusionFileExcludesEveryHost(t *testing.T) {
	for name, body := range map[string]string{"line boundary": "ext-fenced\n", "mid line": "ext-fen", "sentinel then entry": "# end\next-fenced\n"} {
		f := filepath.Join(t.TempDir(), "prefixes.txt")
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		fenceEnv(t, "", f)
		for _, host := range []string{"ext-fenced", "node-1", "mystery-box"} {
			if _, role := ClassifyHost(host); role != RoleExcluded {
				t.Fatalf("%s: ClassifyHost(%q) = %q, want excluded", name, host, role)
			}
		}
	}
}

func TestBuiltinPlaceholderStillExcludes(t *testing.T) {
	fenceEnv(t, "", "")
	for _, host := range hostfence.Builtin() {
		if _, role := ClassifyHost(host + "-1"); role != RoleExcluded {
			t.Fatalf("built-in prefix %q not excluded: %q", host, role)
		}
	}
}
