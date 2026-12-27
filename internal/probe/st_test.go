package probe

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stNow is the clock for storage tests; the st-converted fixture's health file is stamped 30 s before it.
var stNow = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

func stRun(t *testing.T, src Source) (Label, map[string]string) {
	t.Helper()
	facts := map[string]string{}
	return collectStorage(context.Background(), src, Options{}, facts, stNow), facts
}

// healthJSON renders a juicefs-health.json body with the given verdict, aged by age before stNow.
func healthJSON(verdict string, age time.Duration) string {
	return `{"schema":"fleet.juicefs-health.v1","host":"node-1","checked_at":"` + stNow.Add(-age).Format(time.RFC3339) +
		`","mounted":true,"verdict":"` + verdict + `"}` + "\n"
}

func TestStorageFixtures(t *testing.T) {
	cases := []struct {
		dir, want string
		ev        map[string]string
		facts     map[string]string
	}{
		{
			"host-node-1-like", "home",
			map[string]string{"home_on_root": "true", "root_fstype": "ext4"},
			map[string]string{"st.root_fstype": "ext4", "st.home_mount": "/", "st.nas_mounts": "0"},
		},
		{
			"st-converted", "home,local,nas,shared",
			map[string]string{"home_on_root": "false", "nas_mounts": "/mnt/nas"},
			map[string]string{"st.root_fstype": "btrfs", "st.home_mount": "/home", "st.data_mount": "/data", "st.shared_mount": "/shared", "st.nas_mounts": "1"},
		},
		{
			"st-nfs-bad", "home",
			map[string]string{"home_on_root": "true"},
			map[string]string{"st.nas_mounts": "0"},
		},
	}
	for _, c := range cases {
		t.Run(c.dir, func(t *testing.T) {
			l, facts := stRun(t, FixtureSource{Dir: filepath.Join("testdata", c.dir)})
			if l.State != StateObserved || l.Value != c.want {
				t.Fatalf("got %s %q (%s), want observed %q", l.State, l.Value, l.Reason, c.want)
			}
			for k, v := range c.ev {
				if l.Evidence[k] != v {
					t.Errorf("evidence[%s]=%q want %q", k, l.Evidence[k], v)
				}
			}
			for k, v := range c.facts {
				if facts[k] != v {
					t.Errorf("facts[%s]=%q want %q", k, facts[k], v)
				}
			}
		})
	}
}

func TestStorageClasses(t *testing.T) {
	okHealth := healthJSON("OK", 20*time.Second)
	const root = "/dev/sda1 / ext4 rw 0 0\n"
	cases := []struct {
		name, mounts, want string
		health             string // juicefs-health.json body; "" means no file
	}{
		{"root only", root, "home", ""},
		{"home mount", root + "/dev/sdb1 /home xfs rw 0 0\n", "home", ""},
		{"data ext4", root + "/dev/sdb1 /data ext4 rw 0 0\n", "home,local", ""},
		{"data xfs", root + "/dev/sdb1 /data xfs rw 0 0\n", "home,local", ""},
		{"data btrfs", root + "/dev/sdb1 /data btrfs rw,subvol=/@data 0 0\n", "home,local", ""},
		{"data tmpfs rejected", root + "tmpfs /data tmpfs rw 0 0\n", "home", ""},
		{"data nfs rejected", root + "n:/x /data nfs4 rw 0 0\n", "home", ""},
		{"btrfs root subvol @data", "/dev/m / btrfs rw,subvol=@data 0 0\n", "home,local", ""},
		{"btrfs root subvol /@data", "/dev/m / btrfs rw,subvol=/@data 0 0\n", "home,local", ""},
		{"btrfs root subvol @", "/dev/m / btrfs rw,subvol=/@ 0 0\n", "home", ""},
		{"ext4 root opt ignored", "/dev/m / ext4 rw,subvol=@data 0 0\n", "home", ""},
		{"juicefs", root + "JuiceFS:x /shared juicefs rw 0 0\n", "home,shared", okHealth},
		{"fuse.juicefs", root + "JuiceFS:x /shared fuse.juicefs rw 0 0\n", "home,shared", okHealth},
		{"juicefs mounted but no health file", root + "JuiceFS:x /shared fuse.juicefs rw 0 0\n", "home", ""},
		{"shared wrong fs", root + "x /shared fuse.rclone rw 0 0\n", "home", ""},
		{"juicefs wrong target", root + "JuiceFS:x /mnt/shared fuse.juicefs rw 0 0\n", "home", ""},
		{"nfs", root + "n:/x /mnt/a nfs rw 0 0\n", "home,nas", ""},
		{"nfs4", root + "n:/x /mnt/a nfs4 rw 0 0\n", "home,nas", ""},
		{"cifs", root + "//n/x /mnt/a cifs rw 0 0\n", "home,nas", ""},
		{"nfs outside mnt", root + "n:/x /srv/a nfs4 rw 0 0\n", "home", ""},
		{"nfs at /mnt itself", root + "n:/x /mnt nfs4 rw 0 0\n", "home", ""},
		{"nfs prefix lookalike", root + "n:/x /mntx/a nfs4 rw 0 0\n", "home", ""},
		{"sshfs not nas", root + "u@h:/ /mnt/a fuse.sshfs rw 0 0\n", "home", ""},
		{"all", root + "a /home ext4 rw 0 0\nb /data xfs rw 0 0\nJ /shared juicefs rw 0 0\nn:/x /mnt/a nfs4 rw 0 0\n", "home,local,nas,shared", okHealth},
		{"escaped space in nas target", root + "n:/x /mnt/my\\040nas nfs4 rw 0 0\n", "home,nas", ""},
		{"later root shadows", "rootfs / rootfs rw 0 0\n" + root, "home", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "proc/mounts"), c.mounts)
			if c.health != "" {
				mustWrite(t, filepath.Join(dir, "run/fleet/juicefs-health.json"), c.health)
			}
			l, _ := stRun(t, FixtureSource{Dir: dir})
			if l.State != StateObserved || l.Value != c.want {
				t.Fatalf("got %s %q (%s), want %q", l.State, l.Value, l.Reason, c.want)
			}
		})
	}
}

func TestStorageHomeEvidence(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "proc/mounts"), "/dev/sda1 / ext4 rw 0 0\n/dev/sdb1 /home xfs rw 0 0\n")
	l, facts := stRun(t, FixtureSource{Dir: dir})
	if l.Evidence["home_on_root"] != "false" || l.Evidence["home_mount"] != "/home xfs" {
		t.Fatalf("evidence %v", l.Evidence)
	}
	if facts["st.home_mount"] != "/home" {
		t.Fatalf("facts %v", facts)
	}
}

func TestStorageNeverEmitsObj(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "proc/mounts"), "/dev/sda1 / ext4 rw 0 0\ngarage /mnt/obj fuse.s3fs rw 0 0\n")
	l, _ := stRun(t, FixtureSource{Dir: dir})
	if l.Value != "home" {
		t.Fatalf("got %q", l.Value)
	}
}

func TestStorageUnknown(t *testing.T) {
	cases := []struct {
		name  string
		write bool
		body  string
	}{
		{"empty tree", false, ""},
		{"empty file", true, ""},
		{"no root mount", true, "tmpfs /tmp tmpfs rw 0 0\n/dev/sdb1 /home ext4 rw 0 0\n"},
		{"malformed", true, "garbage\nnot enough\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.write {
				mustWrite(t, filepath.Join(dir, "proc/mounts"), c.body)
			}
			l, _ := stRun(t, FixtureSource{Dir: dir})
			if l.State != StateUnknown || l.Value != "" || l.Reason == "" {
				t.Fatalf("got %+v, want unknown with reason", l)
			}
		})
	}
}

func TestParseMountsMalformedCounted(t *testing.T) {
	rows, bad := parseMounts("/dev/a / ext4 rw 0 0\nshort line\n\n")
	if len(rows) != 1 || bad != 1 {
		t.Fatalf("rows=%d bad=%d", len(rows), bad)
	}
}

// TestSharedHealthGate: st.shared is offered only for a juicefs mount AND a fresh verdict of exactly OK.
func TestSharedHealthGate(t *testing.T) {
	const mounts = "/dev/sda1 / ext4 rw 0 0\nJuiceFS:x /shared fuse.juicefs rw 0 0\n"
	cases := []struct {
		name   string
		body   string // "" = no file
		shared bool
		why    string // substring expected in evidence shared_health when withheld
	}{
		{"fresh OK", healthJSON("OK", 10*time.Second), true, ""},
		{"OK at the age limit", healthJSON("OK", juicefsHealthMaxAge), true, ""},
		{"missing file", "", false, "unreadable"},
		{"DEGRADED", healthJSON("DEGRADED", 10*time.Second), false, `verdict "DEGRADED"`},
		{"UNKNOWN", healthJSON("UNKNOWN", 10*time.Second), false, `verdict "UNKNOWN"`},
		{"empty verdict", healthJSON("", 10*time.Second), false, "verdict"},
		{"lowercase ok is not OK", healthJSON("ok", 10*time.Second), false, "verdict"},
		{"stale OK", healthJSON("OK", juicefsHealthMaxAge+time.Second), false, "stale"},
		{"OK from the future", healthJSON("OK", -10*time.Minute), false, "future"},
		{"OK two seconds ahead (no skew allowance)", healthJSON("OK", -2*time.Second), false, "future"},
		{"OK one second ahead (boundary: any allowance >= 1s goes red)", healthJSON("OK", -time.Second), false, "future"},
		{"OK at exactly now", healthJSON("OK", 0), true, ""},
		{"not JSON", "verdict=OK\n", false, "not valid JSON"},
		{"empty file", " ", false, "not valid JSON"},
		{"no checked_at", `{"verdict":"OK"}`, false, "checked_at"},
		{"bad checked_at", `{"verdict":"OK","checked_at":"yesterday"}`, false, "checked_at"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "proc/mounts"), mounts)
			if c.name != "missing file" {
				mustWrite(t, filepath.Join(dir, "run/fleet/juicefs-health.json"), c.body)
			}
			l, facts := stRun(t, FixtureSource{Dir: dir})
			if l.State != StateObserved {
				t.Fatalf("got %s (%s)", l.State, l.Reason)
			}
			has := strings.Contains(","+l.Value+",", ",shared,")
			if has != c.shared {
				t.Fatalf("label %q: shared=%v want %v", l.Value, has, c.shared)
			}
			if !c.shared {
				if !strings.HasPrefix(l.Evidence["shared_health"], "withheld: ") || !strings.Contains(l.Evidence["shared_health"], c.why) {
					t.Errorf("evidence shared_health=%q, want withheld with %q", l.Evidence["shared_health"], c.why)
				}
			} else if l.Evidence["shared_health"] != "OK" || facts["st.shared_health"] != "OK" {
				t.Errorf("OK path evidence %v facts %v", l.Evidence, facts)
			}
		})
	}
}

// A health file alone never creates st.shared: the mount must be there too.
func TestSharedHealthWithoutMountOffersNothing(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "proc/mounts"), "/dev/sda1 / ext4 rw 0 0\n")
	mustWrite(t, filepath.Join(dir, "run/fleet/juicefs-health.json"), healthJSON("OK", time.Second))
	l, _ := stRun(t, FixtureSource{Dir: dir})
	if l.Value != "home" {
		t.Fatalf("got %q, want home", l.Value)
	}
	if _, ok := l.Evidence["shared_health"]; ok {
		t.Errorf("health must not be consulted without a mount: %v", l.Evidence)
	}
}

// SharedHealth is exported for fleet-mesh: call it directly, without the storage collector, on each refuse rule.
func TestSharedHealthExported(t *testing.T) {
	cases := []struct {
		name string
		body string // "" = no file
		ok   bool
	}{
		{"fresh OK", healthJSON("OK", 5*time.Second), true},
		{"missing file", "", false},
		{"bad JSON", "not json", false},
		{"missing checked_at", `{"verdict":"OK"}`, false},
		{"unparseable checked_at", `{"verdict":"OK","checked_at":"soon"}`, false},
		{"verdict not exactly OK", healthJSON("ok", time.Second), false},
		{"older than 3 minutes", healthJSON("OK", juicefsHealthMaxAge+time.Second), false},
		{"ahead of now", healthJSON("OK", -time.Second), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.body != "" {
				mustWrite(t, filepath.Join(dir, "run/fleet/juicefs-health.json"), c.body)
			}
			ok, detail := SharedHealth(FixtureSource{Dir: dir}, stNow)
			if ok != c.ok || detail == "" {
				t.Errorf("SharedHealth = %v, %q; want ok=%v with a detail", ok, detail, c.ok)
			}
		})
	}
}
