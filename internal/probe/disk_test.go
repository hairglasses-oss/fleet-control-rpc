package probe

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func diskFixture(t *testing.T, mounts string, statfs map[string]string) FixtureSource {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("proc/mounts", mounts)
	for path, body := range statfs {
		write("statfs/"+sanitize(path), body)
	}
	return FixtureSource{Dir: dir}
}

const mountsRootData = "/dev/mapper/root / btrfs rw,noatime 0 0\n" +
	"/dev/mapper/root /home btrfs rw 0 0\n" +
	"/dev/mapper/root /data btrfs rw,noatime 0 0\n"

func TestCollectDisk(t *testing.T) {
	src := diskFixture(t, mountsRootData, map[string]string{"/": "1000 400\n", "/data": "2000 100"})
	facts := map[string]string{}
	collectDisk(src, facts)
	want := map[string]string{
		"disk.root.size_bytes": "1000", "disk.root.avail_bytes": "400", "disk.root.fstype": "btrfs",
		"disk.data.size_bytes": "2000", "disk.data.avail_bytes": "100", "disk.data.fstype": "btrfs",
	}
	if len(facts) != len(want) {
		t.Fatalf("facts %v", facts)
	}
	for k, v := range want {
		if facts[k] != v {
			t.Errorf("%s = %q want %q", k, facts[k], v)
		}
	}
}

func TestCollectDiskAbsent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mounts string
		statfs map[string]string
		want   []string
	}{
		{"no /data mount", "/dev/x / ext4 rw 0 0\n", map[string]string{"/": "10 5", "/data": "10 5"}, []string{"disk.root.size_bytes", "disk.root.avail_bytes", "disk.root.fstype"}},
		{"statfs fails", mountsRootData, map[string]string{"/data": "10 5"}, []string{"disk.data.size_bytes", "disk.data.avail_bytes", "disk.data.fstype"}},
		{"avail over size", mountsRootData, map[string]string{"/": "10 11", "/data": "0 0"}, nil},
		{"no mounts file", "", nil, nil},
	} {
		src := diskFixture(t, tc.mounts, tc.statfs)
		if tc.name == "no mounts file" {
			os.Remove(filepath.Join(src.Dir, "proc/mounts"))
		}
		facts := map[string]string{}
		collectDisk(src, facts)
		if len(facts) != len(tc.want) {
			t.Errorf("%s: facts %v want keys %v", tc.name, facts, tc.want)
		}
		for _, k := range tc.want {
			if _, ok := facts[k]; !ok {
				t.Errorf("%s: missing %s", tc.name, k)
			}
		}
	}
	// A Source without Statfs publishes nothing.
	facts := map[string]string{}
	collectDisk(noStatfs{diskFixture(t, mountsRootData, map[string]string{"/": "1 1"})}, facts)
	if len(facts) != 0 {
		t.Fatalf("no-statfs source: %v", facts)
	}
}

type noStatfs struct{ f FixtureSource }

func (n noStatfs) ReadFile(p string) ([]byte, error) { return n.f.ReadFile(p) }
func (n noStatfs) Glob(p string) ([]string, error)   { return n.f.Glob(p) }
func (n noStatfs) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return n.f.Run(ctx, name, args...)
}

// TestCollectDiskLive reads this host's real root filesystem.
func TestCollectDiskLive(t *testing.T) {
	facts := map[string]string{}
	collectDisk(RealSource{Root: "/", NoExec: true}, facts)
	size, err1 := strconv.ParseUint(facts["disk.root.size_bytes"], 10, 64)
	avail, err2 := strconv.ParseUint(facts["disk.root.avail_bytes"], 10, 64)
	if err1 != nil || err2 != nil || size == 0 || avail > size {
		t.Fatalf("live root facts %v", facts)
	}
}
