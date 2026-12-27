package probe

import (
	"errors"
	"strconv"
	"strings"
)

// Disk facts: free space on the filesystems an agent host writes, so the
// host standard's "btrfs free under 10%" alert has a series behind it. Facts
// only; no label, seat or error changes.
//
//	disk.<mount>.size_bytes   filesystem size (statfs f_blocks x f_bsize)
//	disk.<mount>.avail_bytes  space an unprivileged writer can use (f_bavail x f_bsize)
//	disk.<mount>.fstype       filesystem type from /proc/mounts
//
// <mount> is "root" for / and "data" for /data (the @data subvolume of the host
// standard), each only when /proc/mounts lists that exact mount point.
// On btrfs, statfs's available figure is the kernel's own estimate across data
// chunks and unallocated space; it is not `btrfs filesystem usage`, which needs
// root. A mount that cannot be read publishes nothing: absent, never zero.

// Statfser is the optional filesystem-usage side of a Source. A Source without
// it makes the disk facts unobservable, never wrong.
type Statfser interface {
	Statfs(path string) (sizeBytes, availBytes uint64, err error)
}

// diskMounts are the mount points the probe reports, by fact name.
var diskMounts = []struct{ name, path string }{{"root", "/"}, {"data", "/data"}}

func collectDisk(src Source, facts map[string]string) {
	sf, ok := src.(Statfser)
	if !ok {
		return
	}
	raw, err := src.ReadFile("/proc/mounts")
	if err != nil {
		return
	}
	types := mountTypes(string(raw))
	for _, m := range diskMounts {
		fstype, listed := types[m.path]
		if !listed {
			continue
		}
		size, avail, err := sf.Statfs(m.path)
		if err != nil || size == 0 || avail > size {
			continue
		}
		facts["disk."+m.name+".size_bytes"] = strconv.FormatUint(size, 10)
		facts["disk."+m.name+".avail_bytes"] = strconv.FormatUint(avail, 10)
		if fstype != "" {
			facts["disk."+m.name+".fstype"] = fstype
		}
	}
}

// mountTypes maps each mount point in a /proc/mounts body to its filesystem
// type; the last entry for a mount point wins (the one stacked on top).
func mountTypes(body string) map[string]string {
	rows, _ := parseMounts(body)
	out := map[string]string{}
	for _, r := range rows {
		if fstypeOK(r.FSType) {
			out[r.Target] = r.FSType
		} else {
			out[r.Target] = ""
		}
	}
	return out
}

func fstypeOK(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// Statfs reads a fixture file statfs/<sanitized path> holding "size avail".
func (f FixtureSource) Statfs(p string) (uint64, uint64, error) {
	b, err := f.ReadFile("/statfs/" + sanitize(p))
	if err != nil {
		return 0, 0, err
	}
	fs := strings.Fields(string(b))
	if len(fs) != 2 {
		return 0, 0, errors.New("fixture: statfs wants two numbers")
	}
	size, err1 := strconv.ParseUint(fs[0], 10, 64)
	avail, err2 := strconv.ParseUint(fs[1], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, errors.New("fixture: statfs numbers")
	}
	return size, avail, nil
}
