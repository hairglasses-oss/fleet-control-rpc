package probe

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Facts published for the desktop session (fixed vocabulary; the controller
// re-validates every value, see internal/controller/store/hostfacts.go):
//
//	compositor        niri | hyprland | kwin | gnome | none | unknown
//	host_map.mtime    RFC 3339 UTC mtime of the niri host-map file, or "absent"
//
// Nothing else is read for either: compositor comes from the comm names of
// the probe's own processes (no argv, no window titles), host_map.mtime from a
// stat of the file (its contents are never opened).
const (
	FactCompositor   = "compositor"
	FactHostMapMtime = "host_map.mtime"

	CompositorNiri     = "niri"
	CompositorHyprland = "hyprland"
	CompositorKwin     = "kwin"
	CompositorGnome    = "gnome"
	CompositorNone     = "none"
	CompositorUnknown  = "unknown"

	// HostMapAbsent is the host_map.mtime value for a file that does not exist.
	HostMapAbsent = "absent"
)

func (o Options) getenv(k string) string {
	if o.Getenv != nil {
		return o.Getenv(k)
	}
	return os.Getenv(k)
}

func (o Options) uid() int {
	if o.UID != nil {
		return *o.UID
	}
	return os.Getuid()
}

// compositorOfComm maps one /proc/<pid>/comm name to a compositor, "" if none.
// Linux truncates comm to 15 bytes; every name here is shorter.
func compositorOfComm(comm string) string {
	switch strings.ToLower(strings.TrimSpace(comm)) {
	case "niri":
		return CompositorNiri
	case "hyprland":
		return CompositorHyprland
	case "kwin_wayland", "kwin_x11":
		return CompositorKwin
	case "gnome-shell":
		return CompositorGnome
	}
	return ""
}

// collectCompositor scans /proc/*/comm of processes owned by uid. unknown
// means the scan could not be trusted (no /proc, a Source that cannot stat,
// owner hidden, or no process of this uid readable); none means it ran and
// nothing matched. With several matches the order niri, hyprland, kwin, gnome
// wins.
func collectCompositor(src Source, uid int) string {
	comms, err := src.Glob("/proc/[0-9]*/comm")
	if err != nil || len(comms) == 0 {
		return CompositorUnknown
	}
	seen := map[string]bool{}
	scanned := 0
	for _, c := range comms {
		fi, ok, err := statOf(src, filepath.Dir(c))
		if !ok {
			return CompositorUnknown
		}
		if err != nil {
			continue // the process exited between Glob and Stat
		}
		owner, known := ownerUID(fi)
		if !known {
			return CompositorUnknown
		}
		if owner != uid {
			continue
		}
		b, err := src.ReadFile(c)
		if err != nil {
			continue
		}
		scanned++
		if k := compositorOfComm(string(b)); k != "" {
			seen[k] = true
		}
	}
	if scanned == 0 {
		return CompositorUnknown
	}
	for _, k := range []string{CompositorNiri, CompositorHyprland, CompositorKwin, CompositorGnome} {
		if seen[k] {
			return k
		}
	}
	return CompositorNone
}

// hostMapPath is ${HG_HOST_SORT_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/niri/host-map.json};
// empty when none of the variables is set.
func hostMapPath(getenv func(string) string) string {
	if p := getenv("HG_HOST_SORT_STATE"); p != "" {
		return p
	}
	if x := getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "niri", "host-map.json")
	}
	if h := getenv("HOME"); h != "" {
		return filepath.Join(h, ".local", "state", "niri", "host-map.json")
	}
	return ""
}

// collectHostMap publishes host_map.mtime. A stat failure other than "does
// not exist", or a Source that cannot stat, publishes nothing.
func collectHostMap(src Source, o Options, facts map[string]string) {
	p := hostMapPath(o.getenv)
	if p == "" {
		return
	}
	fi, ok, err := statOf(src, p)
	switch {
	case !ok:
	case err == nil:
		facts[FactHostMapMtime] = fi.ModTime().UTC().Format(time.RFC3339)
	case errors.Is(err, fs.ErrNotExist):
		facts[FactHostMapMtime] = HostMapAbsent
	}
}

// collectDesktopFacts adds the compositor and host-map facts.
func collectDesktopFacts(src Source, o Options, facts map[string]string) {
	facts[FactCompositor] = collectCompositor(src, o.uid())
	collectHostMap(src, o, facts)
}
