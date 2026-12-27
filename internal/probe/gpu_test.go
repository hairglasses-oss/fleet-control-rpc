package probe

import (
	"context"
	"path/filepath"
	"testing"
)

const smiFile = "/cmd/nvidia-smi.__query_gpu=name,memory.total,driver_version.out"

func pciDev(t *testing.T, root, addr, vendor, class string) {
	t.Helper()
	mustWrite(t, root+"/sys/bus/pci/devices/"+addr+"/vendor", vendor+"\n")
	mustWrite(t, root+"/sys/bus/pci/devices/"+addr+"/class", class+"\n")
}

func TestCollectGPUFixtures(t *testing.T) {
	for _, tc := range []struct {
		name, dir, value, state, reasonHas string
		vramMiB                            string
	}{
		{"node-1 boundary 10240 MiB", "testdata/host-node-1-like", "cuda:10", StateObserved, "10 GiB", "10240"},
		{"8192 MiB is none", "testdata/gpu-8g", "none", StateObserved, "under 10 GiB", "8192"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := map[string]string{}
			l := collectGPU(context.Background(), FixtureSource{Dir: filepath.FromSlash(tc.dir)}, facts)
			if l.State != tc.state || l.Value != tc.value || l.Axis != AxisGPU {
				t.Fatalf("got %+v", l)
			}
			if facts["gpu.vram_mib"] != tc.vramMiB || facts["gpu.name"] == "" || facts["gpu.driver"] == "" {
				t.Errorf("facts: %v", facts)
			}
			if l.Evidence["nvidia-smi.mib"] != tc.vramMiB || l.Evidence["nvidia-smi.driver"] == "" {
				t.Errorf("evidence: %v", l.Evidence)
			}
		})
	}
	// node-1 specifics
	facts := map[string]string{}
	l := collectGPU(context.Background(), FixtureSource{Dir: "testdata/host-node-1-like"}, facts)
	if facts["gpu.name"] != "NVIDIA GeForce RTX 3080" || facts["gpu.driver"] != "610.57.04" {
		t.Errorf("node-1 facts: %v", facts)
	}
	if l.Evidence["nvidia-smi.name"] != "NVIDIA GeForce RTX 3080" {
		t.Errorf("node-1 evidence: %v", l.Evidence)
	}
}

func TestCollectGPUParse(t *testing.T) {
	for _, tc := range []struct {
		name, body, value, state, reasonHas string
	}{
		{"10239 just under", "X, 10239, 1.0\n", "none", StateObserved, "under 10 GiB"},
		{"10240 exactly", "X, 10240, 1.0\n", "cuda:10", StateObserved, ""},
		{"24576 is 24", "RTX 4090, 24564, 1.0\n", "cuda:23", StateObserved, ""},
		{"floor 24576", "A, 24576, 1.0\n", "cuda:24", StateObserved, ""},
		{"largest of two", "Small, 4096, 1.0\nBig, 12288, 1.0\n", "cuda:12", StateObserved, ""},
		{"several small", "A, 4096, 1.0\nB, 8192, 1.0\n", "none", StateObserved, "under 10 GiB"},
		{"name with comma", "Foo, Bar Ed., 16384, 2.0\n", "cuda:16", StateObserved, ""},
		{"no trailing newline", "X, 11264, 1.0", "cuda:11", StateObserved, ""},
		{"empty output", "", "", StateUnknown, "unparsable"},
		{"blank lines only", "\n\n", "", StateUnknown, "unparsable"},
		{"two fields", "X, 10240\n", "", StateUnknown, "unparsable"},
		{"non numeric mem", "X, [N/A], 1.0\n", "", StateUnknown, "unparsable"},
		{"zero mem", "X, 0, 1.0\n", "", StateUnknown, "unparsable"},
		{"empty driver", "X, 10240, \n", "", StateUnknown, "unparsable"},
		{"one bad row poisons", "A, 12288, 1.0\ngarbage\n", "", StateUnknown, "unparsable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mustWrite(t, root+smiFile, tc.body)
			facts := map[string]string{}
			l := collectGPU(context.Background(), FixtureSource{Dir: root}, facts)
			if l.State != tc.state || l.Value != tc.value {
				t.Fatalf("got %+v", l)
			}
			if tc.reasonHas != "" && !containsStr(l.Reason, tc.reasonHas) {
				t.Errorf("reason %q lacks %q", l.Reason, tc.reasonHas)
			}
			if tc.state == StateUnknown && len(facts) != 0 {
				t.Errorf("unknown must not write facts: %v", facts)
			}
		})
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestCollectGPUNilFacts(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, root+smiFile, "X, 10240, 1.0\n")
	if l := collectGPU(context.Background(), FixtureSource{Dir: root}, nil); l.Value != "cuda:10" {
		t.Fatalf("got %+v", l)
	}
}

func TestCollectGPUCommandFailure(t *testing.T) {
	const vNV, vIntel, vAMD = "0x10de", "0x8086", "0x1002"
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string)
		value string
		state string
		why   string
	}{
		{"empty tree", func(t *testing.T, root string) {}, "", StateUnknown, "PCI device list unavailable"},
		{"intel only", func(t *testing.T, root string) {
			pciDev(t, root, "0000:00:02.0", vIntel, "0x030000")
		}, "none", StateObserved, "no NVIDIA PCI device"},
		{"amd gpu and nvidia nic", func(t *testing.T, root string) {
			pciDev(t, root, "0000:03:00.0", vAMD, "0x030000")
			pciDev(t, root, "0000:04:00.0", vNV, "0x020000")
		}, "none", StateObserved, "no NVIDIA PCI device"},
		{"nvidia audio function only", func(t *testing.T, root string) {
			pciDev(t, root, "0000:01:00.1", vNV, "0x040300")
		}, "none", StateObserved, "no NVIDIA PCI device"},
		{"nvidia vga present", func(t *testing.T, root string) {
			pciDev(t, root, "0000:00:02.0", vIntel, "0x030000")
			pciDev(t, root, "0000:01:00.0", vNV, "0x030000")
		}, "", StateUnknown, "nvidia device present, nvidia-smi unavailable"},
		{"nvidia 3d controller present", func(t *testing.T, root string) {
			pciDev(t, root, "0000:01:00.0", vNV, "0x030200")
		}, "", StateUnknown, "nvidia device present, nvidia-smi unavailable"},
		{"vendor without 0x prefix", func(t *testing.T, root string) {
			pciDev(t, root, "0000:01:00.0", "10DE", "0x030000")
		}, "", StateUnknown, "nvidia device present, nvidia-smi unavailable"},
		{"malformed vendor", func(t *testing.T, root string) {
			pciDev(t, root, "0000:00:02.0", vIntel, "0x030000")
			pciDev(t, root, "0000:01:00.0", "zzzz", "0x030000")
		}, "", StateUnknown, "unreadable"},
		{"nvidia vendor class missing", func(t *testing.T, root string) {
			mustWrite(t, root+"/sys/bus/pci/devices/0000:01:00.0/vendor", vNV+"\n")
		}, "", StateUnknown, "unreadable"},
		{"nvidia class malformed", func(t *testing.T, root string) {
			pciDev(t, root, "0000:01:00.0", vNV, "display")
		}, "", StateUnknown, "unreadable"},
		{"vendor file absent for device", func(t *testing.T, root string) {
			mustWrite(t, root+"/sys/bus/pci/devices/0000:00:02.0/class", "0x030000\n")
		}, "", StateUnknown, "PCI device list unavailable"},
	} {
		for _, mode := range []string{"err fixture", "no fixture"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				if mode == "err fixture" {
					mustWrite(t, root+"/cmd/nvidia-smi.err", "")
				}
				tc.setup(t, root)
				facts := map[string]string{}
				l := collectGPU(context.Background(), FixtureSource{Dir: root}, facts)
				if l.State != tc.state || l.Value != tc.value || !containsStr(l.Reason, tc.why) {
					t.Fatalf("got %+v want value=%q state=%s why=%q", l, tc.value, tc.state, tc.why)
				}
				if len(facts) != 0 {
					t.Errorf("no facts without nvidia-smi: %v", facts)
				}
			})
		}
	}
}

func TestCollectGPUNoExec(t *testing.T) {
	// A RealSource that refuses to run commands behaves like a failed command.
	root := t.TempDir()
	pciDev(t, root, "0000:01:00.0", "0x10de", "0x030000")
	l := collectGPU(context.Background(), noExecSource{FixtureSource{Dir: root}}, map[string]string{})
	if l.State != StateUnknown || !containsStr(l.Reason, "nvidia-smi unavailable") {
		t.Fatalf("got %+v", l)
	}
}

type noExecSource struct{ FixtureSource }

func (noExecSource) Run(context.Context, string, ...string) ([]byte, error) { return nil, ErrNoExec }
