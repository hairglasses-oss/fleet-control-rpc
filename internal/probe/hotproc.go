package probe

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The hotproc collector reports long-lived CPU-heavy processes of the agent's
// own uid: the leftover spin loops that held one host at load 39 on 12 CPUs
// with nothing in the probe saying why. It publishes FACTS only: it never
// changes a label, never adds to Report.Errors and never sends a signal.
//
// Facts (fixed vocabulary):
//
//	hotproc.state               observed | error
//	hotproc.reason              error only: no_proc, no_uptime, uid_unreadable, pid_limit, deadline
//	hotproc.count               processes of this uid older than HotProcAge whose lifetime-average
//	                            CPU is above HotProcCPUPct of one CPU, excluding this process and
//	                            its ancestors (observed only)
//	hotproc.closing_scope_count how many of those sit in a login session scope whose State is
//	                            closing; absent when any needed loginctl read failed (observed only)
//	hotproc.top                 up to 5 entries, hottest first, joined by ";", each
//	                            "pid=<pid> start=<RFC3339 UTC> cpu_pct=<int> comm=<comm> argv0=<basename>
//	                            etimes=<s> cgroup=<v2 path> sigcgt=<hex>" (absent when count is 0)
//	hotproc.young_count         the short window: processes of this uid at least
//	                            HotProcYoungAge old but younger than HotProcAge, whose lifetime-
//	                            average CPU is above HotProcYoungCPUPct and whose comm or argv0
//	                            basename contains a HotProcYoungMatch word (default "codex"):
//	                            a young rollout that is spinning. Same exclusions as count;
//	                            absent when the window is off (observed only)
//	hotproc.young_top           up to 5 entries of that window, same format as hotproc.top
//	                            (absent when young_count is 0 or absent)
//
// Only comm and the basename of argv[0] (first word, 40 chars at most) are
// published: the rest of argv can carry credentials or private file names.
// Every published string is reduced to a safe character set so an entry can
// always be split on spaces and ";".
const (
	factHotState   = "hotproc.state"
	factHotReason  = "hotproc.reason"
	factHotCount   = "hotproc.count"
	factHotClosing = "hotproc.closing_scope_count"
	factHotTop     = "hotproc.top"
	factHotYoung   = "hotproc.young_count"
	factHotYTop    = "hotproc.young_top"

	// Defaults for the Options fields.
	DefaultHotProcAge      = 24 * time.Hour
	DefaultHotProcCPUPct   = 10
	DefaultHotProcDeadline = 5 * time.Second
	DefaultHotProcMaxPids  = 20000

	// Defaults of the short window. A negative HotProcYoungAge turns it off.
	DefaultHotProcYoungAge    = 10 * time.Minute
	DefaultHotProcYoungCPUPct = 50
	DefaultHotProcYoungMatch  = "codex"

	hotTopN       = 5
	hotArgv0Max   = 40
	hotCgroupMax  = 200
	hotClkTck     = 100 // USER_HZ: the unit of /proc/<pid>/stat times, 100 on Linux
	hotCmdTimeout = 2 * time.Second
	hotMaxAncest  = 64
)

var sessionScopeRe = regexp.MustCompile(`(?:^|/)session-([0-9]+)\.scope(?:/|$)`)

type hotProc struct {
	pid      int
	cpuPct   float64
	startAt  time.Time
	ageTicks int64
	comm     string
	cgroup   string
}

func hotSafe(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r == '.', r == '_', r == ':', r == '/', r == '@', r == '+', r == '-', r == '\\':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= max {
			break
		}
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

// parseProcStat returns comm, ppid, utime+stime and starttime (clock ticks) of
// one /proc/<pid>/stat body. comm may hold spaces and parentheses, so the split
// is at the LAST ')'.
func parseProcStat(body string) (comm string, ppid int, cpuTicks, start int64, ok bool) {
	l, r := strings.IndexByte(body, '('), strings.LastIndexByte(body, ')')
	if l < 0 || r < l {
		return "", 0, 0, 0, false
	}
	f := strings.Fields(body[r+1:])
	if len(f) < 20 { // starttime is field 22, index 19 after pid and comm
		return "", 0, 0, 0, false
	}
	pp, e1 := strconv.Atoi(f[1])
	ut, e2 := strconv.ParseInt(f[11], 10, 64)
	st, e3 := strconv.ParseInt(f[12], 10, 64)
	sa, e4 := strconv.ParseInt(f[19], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || ut < 0 || st < 0 || sa < 0 {
		return "", 0, 0, 0, false
	}
	return body[l+1 : r], pp, ut + st, sa, true
}

func hotFail(facts map[string]string, reason string) {
	facts[factHotState], facts[factHotReason] = "error", reason
}

func (o Options) hotAge() time.Duration {
	if o.HotProcAge > 0 {
		return o.HotProcAge
	}
	return DefaultHotProcAge
}

func (o Options) hotCPU() float64 {
	if o.HotProcCPUPct > 0 {
		return o.HotProcCPUPct
	}
	return DefaultHotProcCPUPct
}

// hotYoung reports whether the short window is on and its bounds: minimum age
// in ticks, the CPU threshold, and the lowercased name words ("*" alone
// matches every name). The window is off when its age is negative or not below
// HotProcAge.
func (o Options) hotYoung() (on bool, minTicks int64, cpu float64, words []string) {
	age := o.HotProcYoungAge
	if age == 0 {
		age = DefaultHotProcYoungAge
	}
	if age < 0 || age >= o.hotAge() {
		return false, 0, 0, nil
	}
	cpu = o.HotProcYoungCPUPct
	if cpu <= 0 {
		cpu = DefaultHotProcYoungCPUPct
	}
	m := o.HotProcYoungMatch
	if strings.TrimSpace(m) == "" {
		m = DefaultHotProcYoungMatch
	}
	for _, w := range strings.Split(m, ",") {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		words = []string{DefaultHotProcYoungMatch}
	}
	return true, int64(age / time.Second * hotClkTck), cpu, words
}

func hotNameMatch(words []string, names ...string) bool {
	for _, w := range words {
		if w == "*" {
			return true
		}
		for _, n := range names {
			if n != "" && strings.Contains(strings.ToLower(n), w) {
				return true
			}
		}
	}
	return false
}

// hotArgv0 is the safe basename of the first word of argv[0] ("-" when unread).
func hotArgv0(src Source, pid int) string {
	b, err := src.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return "-"
	}
	first := string(b)
	if i := strings.IndexByte(first, 0); i >= 0 {
		first = first[:i]
	}
	if f := strings.Fields(first); len(f) > 0 { // a rewritten title keeps spaces: first word only
		return hotSafe(path.Base(f[0]), hotArgv0Max)
	}
	return "-"
}

// collectHotProc scans /proc through src. See the package comment above.
func collectHotProc(ctx context.Context, src Source, o Options, now time.Time, facts map[string]string) {
	deadline := o.HotProcDeadline
	if deadline <= 0 {
		deadline = DefaultHotProcDeadline
	}
	maxPids := o.HotProcMaxPids
	if maxPids <= 0 {
		maxPids = DefaultHotProcMaxPids
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	upRaw, err := src.ReadFile("/proc/uptime")
	if err != nil {
		hotFail(facts, "no_uptime")
		return
	}
	upF := strings.Fields(string(upRaw))
	upSec := -1.0
	if len(upF) > 0 {
		if v, e := strconv.ParseFloat(upF[0], 64); e == nil && v >= 0 {
			upSec = v
		}
	}
	if upSec < 0 {
		hotFail(facts, "no_uptime")
		return
	}
	upTicks := int64(upSec * hotClkTck)

	stats, err := src.Glob("/proc/[0-9]*/stat")
	if err != nil || len(stats) == 0 {
		hotFail(facts, "no_proc")
		return
	}
	if len(stats) > maxPids {
		hotFail(facts, "pid_limit")
		return
	}
	uid := o.uid()
	minAge := int64(o.hotAge() / time.Second * hotClkTck)
	minCPU := o.hotCPU()
	youngOn, youngMin, youngCPU, youngWords := o.hotYoung()

	self := o.hotSelfPID()
	exclude := map[int]bool{self: true}
	var hot, young []hotProc
	for i, sp := range stats {
		if i%64 == 0 && ctx.Err() != nil {
			hotFail(facts, "deadline")
			return
		}
		dir := filepath.Dir(sp)
		pid, err := strconv.Atoi(path.Base(dir))
		if err != nil {
			continue
		}
		fi, can, err := statOf(src, dir)
		if !can {
			hotFail(facts, "uid_unreadable")
			return
		}
		if err != nil {
			continue // exited between Glob and Stat
		}
		owner, known := ownerUID(fi)
		if !known {
			hotFail(facts, "uid_unreadable")
			return
		}
		if owner != uid {
			continue
		}
		b, err := src.ReadFile(sp)
		if err != nil {
			continue // unreadable or gone: skipped, not an error
		}
		comm, _, cpuTicks, start, ok := parseProcStat(string(b))
		if !ok {
			continue
		}
		age := upTicks - start
		if age <= 0 {
			continue
		}
		pct := float64(cpuTicks) / float64(age) * 100
		hp := hotProc{
			pid: pid, cpuPct: pct, ageTicks: age, comm: comm,
			startAt: now.Add(-time.Duration(age) * time.Second / hotClkTck).UTC(),
		}
		switch {
		case age >= minAge:
			if pct > minCPU {
				hot = append(hot, hp)
			}
		case youngOn && age >= youngMin && pct > youngCPU:
			// The name test reads cmdline, so it runs on CPU-hot young processes only.
			if hotNameMatch(youngWords, comm, hotArgv0(src, pid)) {
				young = append(young, hp)
			}
		}
	}
	if ctx.Err() != nil {
		hotFail(facts, "deadline")
		return
	}

	// Ancestors of this process are never reported: a long-lived parent shell or
	// supervisor is not a leak. A broken chain just ends the walk.
	for p, n := self, 0; p > 1 && n < hotMaxAncest; n++ {
		b, err := src.ReadFile("/proc/" + strconv.Itoa(p) + "/stat")
		if err != nil {
			break
		}
		_, pp, _, _, ok := parseProcStat(string(b))
		if !ok || pp <= 0 {
			break
		}
		exclude[pp] = true
		p = pp
	}
	hot, young = hotKeep(hot, exclude), hotKeep(young, exclude)
	for i := range hot {
		hot[i].cgroup = hotCgroup(src, hot[i].pid)
	}
	facts[factHotState] = "observed"
	facts[factHotCount] = strconv.Itoa(len(hot))
	if n, ok := hotClosingScopes(ctx, src, hot); ok {
		facts[factHotClosing] = strconv.Itoa(n)
	}
	if top := hotTop(src, hot); top != "" {
		facts[factHotTop] = top
	}
	if !youngOn {
		return
	}
	for i := range young {
		young[i].cgroup = hotCgroup(src, young[i].pid)
	}
	facts[factHotYoung] = strconv.Itoa(len(young))
	if top := hotTop(src, young); top != "" {
		facts[factHotYTop] = top
	}
}

// hotKeep drops excluded pids and sorts hottest first (ties by pid).
func hotKeep(ps []hotProc, exclude map[int]bool) []hotProc {
	kept := ps[:0]
	for _, h := range ps {
		if !exclude[h.pid] {
			kept = append(kept, h)
		}
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].cpuPct != kept[j].cpuPct {
			return kept[i].cpuPct > kept[j].cpuPct
		}
		return kept[i].pid < kept[j].pid
	})
	return kept
}

// hotTop joins the first hotTopN entries ("" for none).
func hotTop(src Source, ps []hotProc) string {
	if len(ps) > hotTopN {
		ps = ps[:hotTopN]
	}
	entries := make([]string, 0, len(ps))
	for _, h := range ps {
		entries = append(entries, hotEntry(src, h))
	}
	return strings.Join(entries, ";")
}

func (o Options) hotSelfPID() int {
	if o.HotProcSelfPID != nil {
		return *o.HotProcSelfPID
	}
	return os.Getpid()
}

// hotCgroup is the cgroup v2 path of pid ("-" when it cannot be read).
func hotCgroup(src Source, pid int) string {
	b, err := src.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if err != nil {
		return "-"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "0::") {
			return hotSafe(strings.TrimPrefix(line, "0::"), 4096)
		}
	}
	return "-"
}

func hotCap(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func hotEntry(src Source, h hotProc) string {
	argv0 := hotArgv0(src, h.pid)
	sigcgt := "-"
	if b, err := src.ReadFile("/proc/" + strconv.Itoa(h.pid) + "/status"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "SigCgt:"); ok {
				v = strings.TrimSpace(v)
				if _, err := strconv.ParseUint(v, 16, 64); err == nil && len(v) <= 16 {
					sigcgt = v
				}
				break
			}
		}
	}
	return "pid=" + strconv.Itoa(h.pid) +
		" start=" + h.startAt.Format(time.RFC3339) +
		" cpu_pct=" + strconv.Itoa(int(h.cpuPct+0.5)) +
		" comm=" + hotSafe(h.comm, 16) +
		" argv0=" + argv0 +
		" etimes=" + strconv.FormatInt(h.ageTicks/hotClkTck, 10) +
		" cgroup=" + hotCap(h.cgroup, hotCgroupMax) +
		" sigcgt=" + sigcgt
}

// hotClosingScopes counts the hot processes in a login session scope whose
// State is closing. ok is false when a loginctl read that the count needed
// failed: a partial count is unknown, not a smaller number.
func hotClosingScopes(ctx context.Context, src Source, hot []hotProc) (int, bool) {
	states := map[string]string{}
	n := 0
	for _, h := range hot {
		m := sessionScopeRe.FindStringSubmatch(h.cgroup)
		if m == nil {
			continue
		}
		st, seen := states[m[1]]
		if !seen {
			cctx, cancel := context.WithTimeout(ctx, hotCmdTimeout)
			out, err := src.Run(cctx, "loginctl", "show-session", m[1], "-p", "State", "--value")
			cancel()
			if err != nil {
				return 0, false
			}
			st = strings.TrimSpace(string(out))
			states[m[1]] = st
		}
		if st == "closing" {
			n++
		}
	}
	return n, true
}
