package store

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Probe fact names of the hot-process group (internal/probe/hotproc.go; the
// vocabulary is fixed here too because the report is remote text).
const (
	factHotState   = "hotproc.state"
	factHotReason  = "hotproc.reason"
	factHotCount   = "hotproc.count"
	factHotClosing = "hotproc.closing_scope_count"
	factHotTop     = "hotproc.top"
	factHotYoung   = "hotproc.young_count"
	factHotYTop    = "hotproc.young_top"

	maxHotCount = 10_000_000
)

// hotWordRE is what the agent lets through into comm, argv0, cgroup and sigcgt
// ([A-Za-z0-9._:/@+\-\\], at most 200 chars here); anything else in a received
// entry marks it malformed.
var hotWordRE = regexp.MustCompile(`^[A-Za-z0-9._:/@+\\-]{1,200}$`)

// hotEntryKeys are the eight keys of one hotproc.top entry.
var hotEntryKeys = []string{"pid", "start", "cpu_pct", "comm", "argv0", "etimes", "cgroup", "sigcgt"}

// parseHotProc validates the hotproc.* facts of one report. It returns nil when
// the report carries no hotproc.state. A state other than observed or error, a
// bad count or a bad reason is stored as an error with a fixed reason, never
// as a reading.
func parseHotProc(facts map[string]string, now time.Time) *model.HotProc {
	st, ok := facts[factHotState]
	if !ok {
		return nil
	}
	hp := &model.HotProc{ObservedAt: now.UTC()}
	switch st {
	case model.HotProcError:
		hp.State = model.HotProcError
		hp.Reason = "unspecified"
		if r := facts[factHotReason]; r != "" {
			hp.Reason = "invalid_reason"
			if slotTokenRE.MatchString(r) {
				hp.Reason = r
			}
		}
		return hp
	case model.HotProcObserved:
	default:
		hp.State, hp.Reason = model.HotProcError, "invalid_state"
		return hp
	}
	n, ok := hotInt(facts[factHotCount])
	if !ok {
		hp.State, hp.Reason = model.HotProcError, "invalid_count"
		return hp
	}
	hp.State, hp.Count = model.HotProcObserved, &n
	if c, ok := hotInt(facts[factHotClosing]); ok {
		hp.ClosingScopeCount = &c
	}
	hp.Top, hp.TopUnparsed = parseHotTop(n, facts[factHotTop])
	// The short window is optional: an agent that predates it, or runs
	// with it off, sends no young_count and the group keeps young_count null.
	// A young_count that does not parse is likewise null, never 0.
	if y, ok := hotInt(facts[factHotYoung]); ok {
		hp.YoungCount = &y
		hp.YoungTop, hp.YoungTopUnparsed = parseHotTop(y, facts[factHotYTop])
	}
	return hp
}

// parseHotTop parses up to MaxHotProcTop entries of a ";"-joined top list for a
// count of n ([] when n is 0) and counts the entries that do not parse.
func parseHotTop(n int, raw string) ([]model.HotProcEntry, int) {
	top, bad := []model.HotProcEntry{}, 0
	if n == 0 {
		return top, 0
	}
	for _, r := range strings.Split(raw, ";") {
		if strings.TrimSpace(r) == "" {
			continue
		}
		if len(top) >= model.MaxHotProcTop {
			break
		}
		e, ok := parseHotEntry(r)
		if !ok {
			bad++
			continue
		}
		top = append(top, e)
	}
	return top, bad
}

func hotInt(v string) (int, bool) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > maxHotCount || v != strconv.Itoa(n) {
		return 0, false
	}
	return n, true
}

// parseHotEntry parses one "key=value ..." entry. All eight keys must be present
// once; unknown extra keys are ignored; "-" is a null.
func parseHotEntry(raw string) (model.HotProcEntry, bool) {
	var e model.HotProcEntry
	kv := map[string]string{}
	for _, w := range strings.Fields(raw) {
		k, v, ok := strings.Cut(w, "=")
		if !ok || k == "" || !hotWordRE.MatchString(v) {
			return e, false
		}
		if _, dup := kv[k]; dup {
			return e, false
		}
		kv[k] = v
	}
	for _, k := range hotEntryKeys {
		if _, ok := kv[k]; !ok {
			return e, false
		}
	}
	pid, err := strconv.Atoi(kv["pid"])
	if err != nil || pid <= 0 {
		return e, false
	}
	e.Pid = pid
	if v := kv["start"]; v != "-" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return e, false
		}
		t = t.UTC()
		e.Start = &t
	}
	if v := kv["cpu_pct"]; v != "-" {
		n, ok := hotInt(v)
		if !ok {
			return e, false
		}
		e.CPUPct = &n
	}
	if v := kv["etimes"]; v != "-" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return e, false
		}
		e.Etimes = &n
	}
	word := func(k string) *string {
		if v := kv[k]; v != "-" {
			return &v
		}
		return nil
	}
	e.Comm, e.Argv0, e.Cgroup, e.Sigcgt = word("comm"), word("argv0"), word("cgroup"), word("sigcgt")
	return e, true
}
