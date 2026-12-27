package probe

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
)

// JuiceFSHealthPath is where hosts/juicefs/juicefs-health publishes the verdict for /shared.
const JuiceFSHealthPath = "/run/fleet/juicefs-health.json"

// juicefsHealthMaxAge is three of the health timer's 60 s periods: a dead timer leaves a stale OK behind, and a
// stale OK must not keep advertising st.shared.
const juicefsHealthMaxAge = 3 * time.Minute

// SharedHealth decides whether st.shared (the JuiceFS mount at /shared) may be used. It reads JuiceFSHealthPath
// through src and returns ok=true only for a fresh, parseable verdict of exactly "OK". It refuses (ok=false) when:
//   - the file is missing or unreadable;
//   - the body is not valid JSON;
//   - checked_at is missing or does not parse as RFC 3339;
//   - checked_at is older than 3 minutes (juicefsHealthMaxAge) relative to now;
//   - checked_at is ahead of now (a forged or misdated file; writer and reader share a clock);
//   - the verdict is anything other than exactly "OK" (UNKNOWN, DEGRADED, "ok", empty, ...).
//
// detail is "OK" on success, otherwise a short reason suitable for evidence. fleet-host-probe uses it for the st
// label, and fleet-mesh may reuse it to gate /shared/handoff transfers under the same rule.
func SharedHealth(src Source, now time.Time) (ok bool, detail string) {
	body, err := src.ReadFile(JuiceFSHealthPath)
	if err != nil {
		return false, "health file unreadable: " + err.Error()
	}
	var h struct {
		Verdict   string `json:"verdict"`
		CheckedAt string `json:"checked_at"`
	}
	if err := json.Unmarshal(body, &h); err != nil {
		return false, "health file is not valid JSON"
	}
	at, err := time.Parse(time.RFC3339, h.CheckedAt)
	if err != nil {
		return false, "health checked_at unparseable"
	}
	if age := now.Sub(at); age > juicefsHealthMaxAge {
		return false, "health stale (" + age.Truncate(time.Second).String() + " old)"
	} else if age < 0 {
		// Writer and reader share this host's clock and the writer truncates to whole seconds, so any
		// checked_at ahead of now is a forged or misdated file, not skew.
		return false, "health checked_at is in the future"
	}
	if h.Verdict != "OK" {
		return false, "verdict " + strconv.Quote(h.Verdict)
	}
	return true, "OK"
}

// mountEntry is one parsed /proc/mounts row.
type mountEntry struct {
	Source string
	Target string
	FSType string
	Opts   string
}

// unescapeMount decodes the octal escapes /proc/mounts uses (\040 for space).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseMounts parses /proc/mounts. Rows with fewer than four fields are
// skipped; it reports how many rows were malformed.
func parseMounts(body string) (rows []mountEntry, bad int) {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 4 {
			bad++
			continue
		}
		rows = append(rows, mountEntry{
			Source: unescapeMount(f[0]),
			Target: unescapeMount(f[1]),
			FSType: f[2],
			Opts:   f[3],
		})
	}
	return rows, bad
}

func hasMountOpt(opts, want string) bool {
	for _, o := range strings.Split(opts, ",") {
		if o == want {
			return true
		}
	}
	return false
}

// collectStorage decides which storage classes this host currently offers from
// /proc/mounts. st.obj is a network service, not a mount: collectObj decides it from the services mirror and one
// request to this host's Garage endpoint, never from a mount row. st.shared needs both the JuiceFS
// mount and a fresh OK in /run/fleet/juicefs-health.json; anything else leaves it out (evidence records why).
func collectStorage(ctx context.Context, src Source, o Options, facts map[string]string, now time.Time) Label {
	body, err := src.ReadFile("/proc/mounts")
	if err != nil {
		return unknown(AxisSt, "/proc/mounts unreadable: "+err.Error())
	}
	rows, bad := parseMounts(string(body))

	// Later rows shadow earlier ones for the same target, as in the kernel.
	byTarget := map[string]mountEntry{}
	for _, r := range rows {
		byTarget[r.Target] = r
	}
	root, ok := byTarget["/"]
	if !ok {
		return unknown(AxisSt, "no root (/) mount in /proc/mounts")
	}

	ev := map[string]string{
		"root_fstype": root.FSType,
		"mount_rows":  strconv.Itoa(len(rows)),
	}
	if bad > 0 {
		ev["malformed_rows"] = strconv.Itoa(bad)
	}
	facts["st.root_fstype"] = root.FSType

	classes := map[string]bool{}

	// home: a /home mount, else it lives on root.
	if h, ok := byTarget["/home"]; ok {
		classes["home"] = true
		ev["home_mount"] = h.Target + " " + h.FSType
		ev["home_on_root"] = "false"
		facts["st.home_mount"] = "/home"
	} else {
		classes["home"] = true
		ev["home_on_root"] = "true"
		facts["st.home_mount"] = "/"
	}

	// local: /data mount of a local filesystem, or a btrfs root with subvol=@data.
	if d, ok := byTarget["/data"]; ok {
		switch d.FSType {
		case "btrfs", "ext4", "xfs":
			classes["local"] = true
			ev["data_mount"] = d.Target + " " + d.FSType
			facts["st.data_mount"] = "/data"
		default:
			ev["data_mount_rejected"] = d.Target + " " + d.FSType
		}
	}
	if !classes["local"] && root.FSType == "btrfs" &&
		(hasMountOpt(root.Opts, "subvol=@data") || hasMountOpt(root.Opts, "subvol=/@data")) {
		classes["local"] = true
		ev["data_mount"] = "/ btrfs subvol=@data"
		facts["st.data_mount"] = "/"
	}

	// shared: JuiceFS at /shared.
	if s, ok := byTarget["/shared"]; ok {
		if s.FSType == "juicefs" || s.FSType == "fuse.juicefs" {
			ev["shared_mount"] = s.Target + " " + s.FSType
			facts["st.shared_mount"] = "/shared"
			healthy, detail := SharedHealth(src, now)
			facts["st.shared_health"] = detail
			if healthy {
				classes["shared"] = true
				ev["shared_health"] = "OK"
			} else {
				ev["shared_health"] = "withheld: " + detail
			}
		} else {
			ev["shared_mount_rejected"] = s.Target + " " + s.FSType
		}
	}

	// nas: NFS or CIFS mounts under /mnt.
	var nas []string
	for _, r := range byTarget {
		switch r.FSType {
		case "nfs", "nfs4", "cifs":
			if strings.HasPrefix(r.Target, "/mnt/") && len(r.Target) > len("/mnt/") {
				nas = append(nas, r.Target)
			}
		}
	}
	sort.Strings(nas)
	facts["st.nas_mounts"] = strconv.Itoa(len(nas))
	if len(nas) > 0 {
		classes["nas"] = true
		ev["nas_mounts"] = strings.Join(nas, ",")
	}

	// obj: the Garage endpoint for this host or site answers.
	if ok, detail := collectObj(ctx, src, o, facts); ok {
		classes["obj"] = true
		ev["obj"] = "ok " + facts["st.obj_endpoint"]
	} else if detail != "" {
		ev["obj"] = "withheld: " + detail
	}

	var vals []string
	for c := range classes {
		vals = append(vals, c)
	}
	if len(vals) == 0 {
		return unknown(AxisSt, "no storage class derivable from /proc/mounts")
	}
	sort.Strings(vals)
	return observed(AxisSt, strings.Join(vals, ","), "classes derived from /proc/mounts and the services mirror", ev)
}
