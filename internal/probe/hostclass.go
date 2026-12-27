package probe

import (
	"context"
	"errors"
	"io/fs"
	"sort"
	"strconv"
	"strings"
)

// sleepTargets are the four units the host standard masks on an always-on host.
var sleepTargets = []string{"sleep.target", "suspend.target", "hibernate.target", "hybrid-sleep.target"}

// hostCond is the tri-state result of one condition.
type hostCond int

const (
	condHolds hostCond = iota
	condFails
	condUnknown
)

// collectHostClass derives host=alwayson|mobile (the fleet standard, Resource
// classes). alwayson needs all of: on AC (or no battery), the four sleep
// targets masked, and (laptops only) HandleLidSwitch=ignore. An observed
// failure of any condition is mobile; a condition that could not be read is
// unknown, never mobile ("could not check" is not "may sleep").
func collectHostClass(ctx context.Context, src Source, facts map[string]string) Label {
	ev := map[string]string{}
	setFact := func(k, v string) {
		if facts != nil {
			facts[k] = v
		}
	}

	// Evidence only: chassis type.
	if b, err := src.ReadFile("/sys/class/dmi/id/chassis_type"); err == nil {
		ct := strings.TrimSpace(string(b))
		ev["chassis_type"] = ct
		setFact("host.chassis_type", ct)
	}

	var fails, unknowns []string

	// (a) power source.
	acState, acNote, hasBattery := hostPower(src, ev)
	switch acState {
	case condFails:
		fails = append(fails, acNote)
	case condUnknown:
		unknowns = append(unknowns, acNote)
	}
	switch {
	case acState == condUnknown:
		setFact("host.power_source", "unknown")
	case !hasBattery:
		setFact("host.power_source", "no-battery")
	case acState == condHolds:
		setFact("host.power_source", "ac")
	default:
		setFact("host.power_source", "battery")
	}

	// (b) sleep targets masked.
	slState, slNote := hostSleepMasked(ctx, src, ev)
	switch slState {
	case condFails:
		fails = append(fails, slNote)
		setFact("host.sleep_masked", "false")
	case condUnknown:
		unknowns = append(unknowns, slNote)
		setFact("host.sleep_masked", "unknown")
	default:
		setFact("host.sleep_masked", "true")
	}

	// (c) lid switch. Vacuous without a battery; only meaningful once (a) read.
	switch {
	case acState == condUnknown && !hasBattery:
		// Battery presence could not be established, so neither can (c).
		unknowns = append(unknowns, "lid-ignore not evaluated: battery presence unknown")
		ev["lid_ignore"] = "not evaluated"
		setFact("host.lid_ignore", "unknown")
	case !hasBattery:
		ev["lid_ignore"] = "n/a: no battery supply (desktop), vacuously satisfied"
		setFact("host.lid_ignore", "n/a")
	default:
		ldState, ldNote := hostLidIgnore(src, ev)
		switch ldState {
		case condFails:
			fails = append(fails, ldNote)
			setFact("host.lid_ignore", "false")
		case condUnknown:
			unknowns = append(unknowns, ldNote)
			setFact("host.lid_ignore", "unknown")
		default:
			setFact("host.lid_ignore", "true")
		}
	}

	switch {
	case len(fails) > 0:
		l := observed(AxisHost, "mobile", "may sleep or lose power: "+strings.Join(fails, "; "), ev)
		return l
	case len(unknowns) > 0:
		l := unknown(AxisHost, strings.Join(unknowns, "; "))
		l.Evidence = ev
		return l
	}
	reason := "on AC (or no battery), sleep targets masked, lid ignored"
	if !hasBattery {
		reason = "no battery (desktop), sleep targets masked; lid-ignore vacuous"
	}
	return observed(AxisHost, "alwayson", reason, ev)
}

// hostPower evaluates condition (a). hasBattery reports whether a non-peripheral
// Battery supply exists (meaningful unless the state is condUnknown).
func hostPower(src Source, ev map[string]string) (state hostCond, note string, hasBattery bool) {
	entries, err := src.Glob("/sys/class/power_supply/*")
	if err != nil {
		ev["power_supply"] = "glob error: " + err.Error()
		return condUnknown, "power_supply directory unreadable: " + err.Error(), false
	}
	sort.Strings(entries)
	var batteries, mainsOnline, mainsTotal int
	var unreadable []string
	for _, p := range entries {
		tb, err := src.ReadFile(p + "/type")
		if err != nil {
			unreadable = append(unreadable, p+"/type")
			continue
		}
		typ := strings.TrimSpace(string(tb))
		switch typ {
		case "Battery":
			// A peripheral battery (wireless mouse, UPS-less HID) is not the
			// host's own: scope=Device.
			if sb, err := src.ReadFile(p + "/scope"); err == nil && strings.TrimSpace(string(sb)) == "Device" {
				continue
			}
			batteries++
		case "Mains":
			mainsTotal++
			ob, err := src.ReadFile(p + "/online")
			if err != nil {
				unreadable = append(unreadable, p+"/online")
				continue
			}
			v := strings.TrimSpace(string(ob))
			ev["mains_online:"+baseName(p)] = v
			if v == "1" {
				mainsOnline++
			} else if v != "0" {
				unreadable = append(unreadable, p+"/online="+v)
			}
		}
	}
	ev["battery_count"] = strconv.Itoa(batteries)
	ev["mains_online_count"] = strconv.Itoa(mainsOnline)
	hasBattery = batteries > 0
	if batteries == 0 {
		// Desktop: nothing to be on battery. An unreadable entry cannot
		// change that unless it was the type file of a possible battery.
		if len(unreadable) > 0 {
			return condUnknown, "power_supply entry unreadable or malformed: " + strings.Join(unreadable, ","), false
		}
		return condHolds, "", false
	}
	if mainsOnline > 0 {
		return condHolds, "", true
	}
	if len(unreadable) > 0 {
		return condUnknown, "power_supply entry unreadable or malformed: " + strings.Join(unreadable, ","), true
	}
	if mainsTotal == 0 {
		return condFails, "battery present and no Mains supply online (no Mains supply listed)", true
	}
	return condFails, "on battery: no Mains supply online", true
}

// hostSleepMasked evaluates condition (b).
func hostSleepMasked(ctx context.Context, src Source, ev map[string]string) (hostCond, string) {
	args := append(append([]string{"show"}, sleepTargets...), "-p", "Id,LoadState,UnitFileState")
	out, err := src.Run(ctx, "systemctl", args...)
	if err != nil {
		ev["systemctl_show"] = "failed: " + err.Error()
		return condUnknown, "systemctl show sleep targets failed: " + err.Error()
	}
	load := map[string]string{}
	var id string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			id = ""
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "Id":
			id = v
		case "LoadState":
			if id != "" {
				load[id] = v
			}
		}
	}
	var notMasked, missing []string
	for _, t := range sleepTargets {
		st, ok := load[t]
		if !ok {
			missing = append(missing, t)
			continue
		}
		ev["loadstate:"+t] = st
		if st != "masked" {
			notMasked = append(notMasked, t+"="+st)
		}
	}
	if len(notMasked) > 0 {
		return condFails, "sleep targets not masked: " + strings.Join(notMasked, ",")
	}
	if len(missing) > 0 {
		return condUnknown, "systemctl output lacks LoadState for " + strings.Join(missing, ",")
	}
	return condHolds, ""
}

// hostLidIgnore evaluates condition (c) for a host with a battery.
func hostLidIgnore(src Source, ev map[string]string) (hostCond, string) {
	files := []string{}
	main := "/etc/systemd/logind.conf"
	files = append(files, main)
	drop, err := src.Glob("/etc/systemd/logind.conf.d/*.conf")
	if err != nil {
		return condUnknown, "logind.conf.d unreadable: " + err.Error()
	}
	sort.Strings(drop)
	files = append(files, drop...)

	value, from := "", ""
	for _, f := range files {
		b, err := src.ReadFile(f)
		if err != nil {
			if f == main && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return condUnknown, "logind config unreadable: " + f + ": " + err.Error()
		}
		section := ""
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || line[0] == '#' || line[0] == ';' {
				continue
			}
			if line[0] == '[' {
				section = strings.TrimSpace(strings.Trim(line, "[]"))
				continue
			}
			if section != "Login" {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if ok && strings.TrimSpace(k) == "HandleLidSwitch" {
				value, from = strings.TrimSpace(v), f
			}
		}
	}
	if from == "" {
		ev["HandleLidSwitch"] = "(unset)"
		return condFails, "HandleLidSwitch not set to ignore (unset, default suspend)"
	}
	ev["HandleLidSwitch"] = value
	ev["HandleLidSwitch_source"] = from
	if value != "ignore" {
		return condFails, "HandleLidSwitch=" + value + " (want ignore) in " + from
	}
	return condHolds, ""
}

func baseName(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}
