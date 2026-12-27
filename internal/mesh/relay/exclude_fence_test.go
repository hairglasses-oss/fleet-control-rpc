package relay

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/hostfence"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh"
)

func relayFenceEnv(t *testing.T, inline, file string) {
	t.Helper()
	t.Setenv(hostfence.EnvPrefixes, inline)
	t.Setenv(hostfence.EnvPrefixesFile, file)
	hostfence.Reload()
	t.Cleanup(hostfence.Reload)
}

func TestConfiguredPrefixRefusedByProbeCheck(t *testing.T) {
	f := filepath.Join(t.TempDir(), "prefixes.txt")
	if err := os.WriteFile(f, []byte("ext-fenced\n# end\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	relayFenceEnv(t, "", f)
	for _, host := range []string{"ext-fenced", "ext-fenced-laptop", "ext-fencedbox", "EXT-FENCED.example.invalid", "@ext-fenced-2"} {
		if err := CheckProbeExcluded(host, host); !errors.Is(err, ErrExcludedHost) {
			t.Fatalf("CheckProbeExcluded(%q) = %v, want ErrExcludedHost", host, err)
		}
	}
	if err := CheckProbeExcluded("node-1", "node-1"); err != nil {
		t.Fatalf("node-1 refused after configuration: %v", err)
	}
}

func TestUnusableConfigurationRefusesEveryProbe(t *testing.T) {
	relayFenceEnv(t, "", filepath.Join(t.TempDir(), "absent"))
	for _, host := range []string{"node-1", "studio-host-2", "mystery-box", "cloud-1"} {
		if err := CheckProbeExcluded(host, host); !errors.Is(err, ErrExcludedHost) {
			t.Fatalf("CheckProbeExcluded(%q) = %v, want ErrExcludedHost on unusable configuration", host, err)
		}
	}
	relayFenceEnv(t, "bad/entry", "")
	if err := CheckProbeExcluded("node-1", "node-1"); !errors.Is(err, ErrExcludedHost) {
		t.Fatalf("malformed configuration must refuse every probe, got %v", err)
	}
}

// The mesh policy and the relay probe check read one list; a prefix in either
// must be excluded by both.
func TestMeshAndRelayExclusionListsCannotDrift(t *testing.T) {
	relayFenceEnv(t, "ext-fenced,ext-second", "")
	prefixes, err := hostfence.Prefixes()
	if err != nil {
		t.Fatal(err)
	}
	if len(prefixes) != len(hostfence.Builtin())+2 {
		t.Fatalf("unexpected list %v", prefixes)
	}
	for _, p := range prefixes {
		for _, host := range []string{p, p + "-1"} {
			if _, role := mesh.ClassifyHost(host); role != mesh.RoleExcluded {
				t.Errorf("mesh does not exclude %q (from the shared list)", host)
			}
			if err := CheckProbeExcluded(host, host); !errors.Is(err, ErrExcludedHost) {
				t.Errorf("relay does not exclude %q (from the shared list): %v", host, err)
			}
		}
	}
}

func TestTruncatedExclusionFileRefusesEveryProbe(t *testing.T) {
	for name, body := range map[string]string{"line boundary": "ext-fenced\n", "mid line": "ext-fen", "sentinel then entry": "# end\next-fenced\n"} {
		f := filepath.Join(t.TempDir(), "prefixes.txt")
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		relayFenceEnv(t, "", f)
		for _, host := range []string{"ext-fenced", "node-1", "cloud-1"} {
			if err := CheckProbeExcluded(host, host); !errors.Is(err, ErrExcludedHost) {
				t.Fatalf("%s: CheckProbeExcluded(%q) = %v, want refusal", name, host, err)
			}
		}
	}
}

func TestHyphenOnlyPrefixesAreBuiltin(t *testing.T) {
	relayFenceEnv(t, "", "")
	for p := range hyphenOnlyPrefix {
		found := false
		for _, b := range hostfence.Builtin() {
			if b == p {
				found = true
			}
		}
		if !found {
			t.Fatalf("hyphenOnlyPrefix names %q, which is not in the shared list", p)
		}
	}
}
