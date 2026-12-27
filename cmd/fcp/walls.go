package main

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// wallV is the controller's codexwall object on a /v1/fleet host row
// ; every field that can be null is a pointer so
// unknown is never read as 0.
type wallV struct {
	State string `json:"state"`
	Stale bool   `json:"stale"`
	// FilesCapped: rollouts the host's last scan did not read; the list is
	// incomplete, so zero walled threads is not "none".
	FilesCapped int `json:"files_capped"`
	Counts      *struct {
		StoppedAtWall *int `json:"stopped_at_wall"`
		WalledOpen    *int `json:"walled_open"`
		WallPassed    *int `json:"wall_passed"`
	} `json:"counts"`
	Threads []struct {
		Home     string  `json:"home"`
		State    string  `json:"state"`
		ResetsAt *string `json:"resets_at"`
	} `json:"threads"`
}

// wallHome shortens a Codex home name: codex-acct-01 -> acct-01, .codex -> default.
func wallHome(h string) string {
	h = strings.TrimPrefix(h, "codex-")
	if h == ".codex" {
		return "default"
	}
	return qs(h)
}

// wallTime renders a reset instant in Pacific 12-hour time ("Thu 5:02 PM"), with
// the zone when withZone is set ("Thu 5:02 PM PST"); "?" when unreadable.
func wallTime(rfc string, withZone bool) string {
	t, ok := parseTS(rfc)
	if !ok {
		return unknown
	}
	layout := "Mon 3:04 PM"
	if withZone {
		layout += " MST"
	}
	return t.In(pacific).Format(layout) // pacific: autonext.go
}

// wallCell is the WALL column: "-" when the host reported and has no walled
// thread, "3 stop acct-01 until Thu 5:02 PM" (threads stopped at the wall, the
// home whose wall resets soonest, and when), with " +N open" and " +N passed"
// for walled_open and wall_passed threads. "?" when the host reports nothing
// (absent, no object, an older controller, or no usable counts), "err" when its
// collector failed; a trailing "!" marks a stale reading.
func (h fleetHost) wallCell() string {
	w := h.Codexwall
	if w == nil {
		return unknown
	}
	var s string
	switch {
	case w.State == "error":
		s = "err"
	case w.State != "observed" || w.Counts == nil || w.Counts.StoppedAtWall == nil || w.Counts.WalledOpen == nil || w.Counts.WallPassed == nil:
		s = unknown
	default:
		stop, open, passed := *w.Counts.StoppedAtWall, *w.Counts.WalledOpen, *w.Counts.WallPassed
		switch {
		case stop+open+passed == 0 && w.FilesCapped > 0:
			s = fmt.Sprintf("? %d unread", w.FilesCapped)
		case stop+open+passed == 0:
			s = "-"
		case stop > 0:
			home, until, best := "?", unknown, time.Time{}
			for _, t := range w.Threads {
				if t.State != "stopped_at_wall" {
					continue
				}
				rt := time.Time{}
				if t.ResetsAt != nil {
					if p, ok := parseTS(*t.ResetsAt); ok {
						rt = p
					}
				}
				switch {
				case home == "?":
					home, best = wallHome(t.Home), rt
				case !rt.IsZero() && (best.IsZero() || rt.Before(best)):
					home, best = wallHome(t.Home), rt
				}
			}
			if !best.IsZero() {
				until = wallTime(best.Format(time.RFC3339), false)
			}
			s = fmt.Sprintf("%d stop %s until %s", stop, home, until)
		case open > 0:
			s = strconv.Itoa(open) + " open"
			open = 0
		default:
			s = strconv.Itoa(passed) + " passed"
			passed = 0
		}
		if s != "-" && !strings.HasPrefix(s, "?") {
			if open > 0 {
				s += fmt.Sprintf(" +%d open", open)
			}
			if passed > 0 {
				s += fmt.Sprintf(" +%d passed", passed)
			}
			if w.FilesCapped > 0 {
				s += fmt.Sprintf(" +%d unread", w.FilesCapped)
			}
		}
	}
	if w.Stale {
		s += "!"
	}
	return s
}

// ---- walls ----

type wallsDoc struct {
	GeneratedAt string `json:"generated_at"`
	Complete    *bool  `json:"complete"`
	Incomplete  []struct {
		Hid    string `json:"hid"`
		Reason string `json:"reason"`
	} `json:"incomplete"`
	Hosts []struct {
		Hid         string `json:"hid"`
		State       string `json:"state"`
		Reason      string `json:"reason"`
		Stale       bool   `json:"stale"`
		Truncated   int    `json:"truncated"`
		FilesCapped int    `json:"files_capped"`
	} `json:"hosts"`
	Threads []struct {
		Hid        string  `json:"hid"`
		Home       string  `json:"home"`
		Thread     string  `json:"thread"`
		Cwd        *string `json:"cwd"`
		State      string  `json:"state"`
		WallAt     string  `json:"wall_at"`
		ResetsAt   *string `json:"resets_at"`
		ResetsFrom string  `json:"resets_from"`
		LastRowAt  *string `json:"last_row_at"`
		Stale      bool    `json:"stale"`
	} `json:"threads"`
}

func wallAge(wallAt string, ref time.Time, refOK bool) string {
	t, ok := parseTS(wallAt)
	if !ok || !refOK {
		return unknown
	}
	d := ref.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
	return fmt.Sprintf("%dd%dh", int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour))
}

func renderWalls(w io.Writer, d wallsDoc, now time.Time) {
	ref, refOK := parseTS(d.GeneratedAt)
	if !refOK {
		ref, refOK = now, true
	}
	tw := table(w)
	row(tw, "HOST", "HOME", "THREAD", "STATE", "WALL-AGE", "RESETS", "CWD")
	for _, t := range d.Threads {
		thread := qs(t.Thread)
		if len([]rune(thread)) > 13 {
			thread = string([]rune(thread)[:13])
		}
		resets := unknown
		if t.ResetsAt != nil {
			resets = wallTime(*t.ResetsAt, true)
			if t.ResetsFrom == "home" {
				// Borrowed from a walled sibling on the same home: the
				// thread's own wall row carried no limit window.
				resets += " (home)"
			}
		}
		state := qs(t.State)
		if t.Stale {
			state += "!"
		}
		cwd := unknown
		if t.Cwd != nil {
			cwd = qs(*t.Cwd)
		}
		row(tw, qs(t.Hid), wallHome(t.Home), thread, state, wallAge(t.WallAt, ref, refOK), resets, cwd)
	}
	tw.Flush()
	if len(d.Threads) == 0 {
		fmt.Fprintln(w, "no walled threads reported")
	}
	// An empty list only means "none" for the hosts that reported: name the rest.
	var unk []string
	for _, h := range d.Hosts {
		switch {
		case h.State == "absent":
			unk = append(unk, qs(h.Hid)+" (no report)")
		case h.State == "error":
			unk = append(unk, qs(h.Hid)+" (err "+qs(h.Reason)+")")
		case h.Stale:
			unk = append(unk, qs(h.Hid)+" (stale)")
		}
		if h.Truncated > 0 {
			unk = append(unk, qs(h.Hid)+" (+"+strconv.Itoa(h.Truncated)+" threads not listed)")
		}
		if h.FilesCapped > 0 {
			unk = append(unk, qs(h.Hid)+" ("+strconv.Itoa(h.FilesCapped)+" rollouts not read yet)")
		}
	}
	if len(unk) > 0 {
		fmt.Fprintln(w, "not known: "+strings.Join(unk, ", "))
	}
}

func cmdWalls(c *cli, args []string) error {
	fs := newFlagSet("walls", c.stderr)
	c.globalFlags(fs)
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("walls takes no arguments")
	}
	r, err := c.get("/v1/codex/walls", nil)
	if err != nil {
		return err
	}
	var d wallsDoc
	if err := r.decode(&d); err != nil {
		return err
	}
	if !c.emitJSON(r) {
		renderWalls(c.stdout, d, c.now())
	}
	return wallsIncomplete(d)
}

// wallsIncomplete is exit 2 (UNKNOWN) unless the controller says the list is the
// whole takeover set: a consumer keys on the exit status, not on reading
// files_capped per host. A controller that sends no complete field is unknown too.
func wallsIncomplete(d wallsDoc) error {
	if d.Complete != nil && *d.Complete {
		return nil
	}
	why := []string{}
	for _, g := range d.Incomplete {
		why = append(why, qs(g.Hid)+" ("+qs(g.Reason)+")")
	}
	if d.Complete == nil {
		why = append(why, "controller sent no complete flag")
	} else if len(why) == 0 {
		why = append(why, "no host reports")
	}
	return &exitErr{code: exitUnknown, msg: "fcp: UNKNOWN: walls list incomplete: " + strings.Join(why, ", ")}
}
