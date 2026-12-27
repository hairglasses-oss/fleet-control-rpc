package probe

import (
	"context"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Per-session memory. The seat formula divides MemAvailable by a
// guessed 12 GB per agent; this collector measures what a session really
// holds so the controller can compute a fleet p95 (GET /v1/sessions/memory).
//
// A session is the process tree under a root: a process of the agent's uid
// whose tool name (below) is in SessMemTools and which has no ancestor with a
// tool name. The tree's memory is the sum of Pss from /proc/<pid>/smaps_rollup
// over the root and every descendant (MCP servers, shells, subagents), so
// pages shared between processes are split rather than counted twice. When no
// smaps_rollup is readable the RSS from /proc/<pid>/status is summed instead
// and basis says so. A root with no descendants is an idle pre-spawned process
// (Claude Code keeps one bg-spare warm), counted in idle and left out.
//
// Tool name: the basename of argv[0]; for node/bun/nodejs the basename of
// argv[1]; a "-real" suffix is dropped (codex-real reads codex). comm is not used: Claude Code's comm is its
// version ("2.1.322"). A process whose argv[1] is "daemon" is never a root
// and is a boundary: the sessions below it are their own roots, and its
// subtree is not part of the session that started it (the Claude daemon
// parents every background session and may itself be the child of an
// interactive one).
//
// Facts:
//
//	sessmem.state       observed | error
//	sessmem.reason      error only: no_proc, uid_unreadable, pid_limit, deadline
//	sessmem.basis       pss | rss (observed only)
//	sessmem.<tool>.n    sessions of that tool (observed, only tools with n > 0)
//	sessmem.<tool>.mib  their sizes in MiB, largest first, comma-joined, at
//	                    most SessMemMaxList entries
//	sessmem.idle        idle roots (observed)
//	sessmem.checked_at  RFC 3339 observation time
//
// Read-only: it reads /proc through src and never signals anything.

var SessMemTools = []string{"claude", "codex", "agy", "cline"}

const (
	SessMemMaxList = 64
	sessMemMaxProc = 20000
	sessMemDeadln  = 5 * time.Second
)

type sessProc struct {
	ppid   int
	tool   string
	daemon bool
}

func sessToolOf(cmdline []byte) (tool string, daemon bool) {
	args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	if len(args) == 0 || args[0] == "" {
		return "", false
	}
	first := strings.Fields(args[0])
	if len(first) == 0 {
		return "", false
	}
	name := path.Base(first[0])
	i := 1
	if name == "node" || name == "bun" || name == "nodejs" {
		if len(args) < 2 {
			return "", false
		}
		name, i = path.Base(args[1]), 2
	}
	// Fleet launchers exec the vendor binary as <tool>-real (codex-real on
	// node-4, agy-real, claude-real for the daemon), Observed.
	name = strings.TrimSuffix(name, "-real")
	for _, t := range SessMemTools {
		if t == name {
			return t, len(args) > i && args[i] == "daemon"
		}
	}
	return "", false
}

// sessKiB reads Pss (smaps_rollup) or, failing that, VmRSS (status) in KiB.
func sessKiB(src Source, pid int) (kib int64, pss bool, ok bool) {
	base := "/proc/" + strconv.Itoa(pid)
	if b, err := src.ReadFile(base + "/smaps_rollup"); err == nil {
		if v, ok := kibField(string(b), "Pss:"); ok {
			return v, true, true
		}
	}
	if b, err := src.ReadFile(base + "/status"); err == nil {
		if v, ok := kibField(string(b), "VmRSS:"); ok {
			return v, false, true
		}
	}
	return 0, false, false
}

func kibField(body, key string) (int64, bool) {
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, key) {
			continue
		}
		f := strings.Fields(line[len(key):])
		if len(f) == 0 {
			return 0, false
		}
		v, err := strconv.ParseInt(f[0], 10, 64)
		return v, err == nil && v >= 0
	}
	return 0, false
}

func sessFail(facts map[string]string, reason string) {
	facts["sessmem.state"], facts["sessmem.reason"] = "error", reason
}

func collectSessMem(ctx context.Context, src Source, o Options, now time.Time, facts map[string]string) {
	facts["sessmem.checked_at"] = now.UTC().Format(time.RFC3339)
	ctx, cancel := context.WithTimeout(ctx, sessMemDeadln)
	defer cancel()
	stats, err := src.Glob("/proc/[0-9]*/stat")
	if err != nil || len(stats) == 0 {
		sessFail(facts, "no_proc")
		return
	}
	if len(stats) > sessMemMaxProc {
		sessFail(facts, "pid_limit")
		return
	}
	uid := o.uid()
	procs := map[int]sessProc{}
	for i, sp := range stats {
		if i%64 == 0 && ctx.Err() != nil {
			sessFail(facts, "deadline")
			return
		}
		dir := filepath.Dir(sp)
		pid, err := strconv.Atoi(path.Base(dir))
		if err != nil {
			continue
		}
		fi, can, err := statOf(src, dir)
		if !can {
			sessFail(facts, "uid_unreadable")
			return
		}
		if err != nil {
			continue
		}
		owner, known := ownerUID(fi)
		if !known {
			sessFail(facts, "uid_unreadable")
			return
		}
		if owner != uid {
			continue
		}
		b, err := src.ReadFile(sp)
		if err != nil {
			continue
		}
		_, ppid, _, _, ok := parseProcStat(string(b))
		if !ok {
			continue
		}
		p := sessProc{ppid: ppid}
		if cl, err := src.ReadFile(dir + "/cmdline"); err == nil {
			if t, daemon := sessToolOf(cl); daemon {
				p.daemon = true
			} else if t != "" {
				p.tool = t
			}
		}
		procs[pid] = p
	}
	kids := map[int][]int{}
	for pid, p := range procs {
		kids[p.ppid] = append(kids[p.ppid], pid)
	}
	sizes := map[string][]int64{}
	idle := 0
	anyPss, anyRead := false, false
	for pid, p := range procs {
		if p.tool == "" || sessHasToolAncestor(procs, pid) {
			continue
		}
		if len(kids[pid]) == 0 {
			idle++
			continue
		}
		if ctx.Err() != nil {
			sessFail(facts, "deadline")
			return
		}
		var total int64
		stack := []int{pid}
		seen := map[int]bool{}
		for len(stack) > 0 {
			x := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[x] {
				continue
			}
			seen[x] = true
			for _, k := range kids[x] {
				// The daemon is a boundary: an interactive session that
				// started it does not own the background sessions below it
				// (claude-real --settings -> claude-real daemon).
				if !procs[k].daemon {
					stack = append(stack, k)
				}
			}
			if v, pss, ok := sessKiB(src, x); ok {
				total += v
				anyRead = true
				anyPss = anyPss || pss
			}
		}
		sizes[p.tool] = append(sizes[p.tool], (total+512)/1024)
	}
	facts["sessmem.state"] = "observed"
	facts["sessmem.idle"] = strconv.Itoa(idle)
	facts["sessmem.basis"] = "rss"
	if anyPss || !anyRead {
		facts["sessmem.basis"] = "pss"
	}
	for _, t := range SessMemTools {
		v := sizes[t]
		if len(v) == 0 {
			continue
		}
		sort.Slice(v, func(i, j int) bool { return v[i] > v[j] })
		facts["sessmem."+t+".n"] = strconv.Itoa(len(v))
		if len(v) > SessMemMaxList {
			v = v[:SessMemMaxList]
		}
		parts := make([]string, len(v))
		for i, x := range v {
			parts[i] = strconv.FormatInt(x, 10)
		}
		facts["sessmem."+t+".mib"] = strings.Join(parts, ",")
	}
}

// sessHasToolAncestor walks ppid links (bounded) looking for a tool process.
func sessHasToolAncestor(procs map[int]sessProc, pid int) bool {
	q := procs[pid].ppid
	for i := 0; i < 256; i++ {
		p, ok := procs[q]
		if !ok {
			return false
		}
		if p.daemon {
			return false
		}
		if p.tool != "" {
			return true
		}
		q = p.ppid
	}
	return false
}
