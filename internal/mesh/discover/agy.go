package discover

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type AgyOptions struct {
	Proc  Proc
	Panes map[int]string
	Host  string
	Comm  []string
}

var (
	hazard5Prefixes = []string{"blocked-cid-0001", "blocked-cid-0002", "blocked-cid-0003", "blocked-cid-0004"}
	swarmWorkerRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

func IsHazard5CID(cid string) bool {
	s := strings.ToLower(strings.TrimSpace(cid))
	if s == "" {
		return false
	}
	parts := strings.Split(s, ":")
	for _, p := range parts {
		p = strings.TrimSpace(p)
		for _, bad := range hazard5Prefixes {
			if strings.HasPrefix(p, bad) {
				return true
			}
		}
	}
	return false
}

func ValidSwarmWorkerName(name string) bool {
	s := strings.TrimSpace(name)
	if s == "" || s == "coordinator" || s == "all" || strings.HasPrefix(s, "coordinator-") {
		return false
	}
	return swarmWorkerRe.MatchString(s)
}

func ParseVirtualSwarmWorker(threadID, parentThreadID string) (string, string, bool) {
	raw := strings.TrimSpace(threadID)
	parent, worker, ok := strings.Cut(raw, ":")
	if !ok {
		return "", "", false
	}
	parent = strings.ToLower(strings.TrimSpace(parent))
	worker = strings.TrimSpace(worker)
	if !nativeUUID.MatchString(parent) || IsHazard5CID(parent) || !ValidSwarmWorkerName(worker) {
		return "", "", false
	}
	if parentThreadID != "" && strings.ToLower(strings.TrimSpace(parentThreadID)) != parent {
		return "", "", false
	}
	return parent, worker, true
}

func ReadBootID(proc Proc) string {
	root := proc.Root
	if root == "" {
		root = "/proc"
	}
	b, err := os.ReadFile(filepath.Join(root, "sys", "kernel", "random", "boot_id"))
	if err != nil && root != "/proc" {
		b, err = os.ReadFile("/proc/sys/kernel/random/boot_id")
	}
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(b)))
}

type agyRuntimeSessionMeta struct {
	Pid            int    `json:"pid"`
	LsAddress      string `json:"ls_address"`
	ConversationID string `json:"conversation_id"`
	Port           int    `json:"port"`
	Host           string `json:"host"`
	ProcStart      string `json:"proc_start"`
	BootID         string `json:"boot_id"`
	UpdatedAt      string `json:"updated_at"`
}

func VerifyAgyRuntimeSession(proc Proc, pid, uid int, wantCID string) (string, string, error) {
	cid := strings.ToLower(strings.TrimSpace(wantCID))
	if !nativeUUID.MatchString(cid) || IsHazard5CID(cid) || pid <= 1 {
		return "", "", errors.New("invalid_agy_runtime_target")
	}
	if proc.Root == "" {
		proc.Root = "/proc"
	}
	pdir := filepath.Join(proc.Root, strconv.Itoa(pid))
	pst, err := os.Stat(pdir)
	if err != nil {
		return "", "", errors.New("agy_process_not_alive")
	}
	if psys, ok := pst.Sys().(*syscall.Stat_t); ok && uid >= 0 && int(psys.Uid) != uid {
		return "", "", errors.New("agy_process_owner_mismatch")
	}
	liveStart, err := proc.StartTime(pid)
	if err != nil || liveStart == "" {
		return "", "", errors.New("agy_process_start_unavailable")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", "", errors.New("agy_home_unavailable")
	}
	endpointFile := filepath.Join(home, ".gemini", "antigravity-cli", "runtime", "sessions", cid+".json")
	st, err := os.Lstat(endpointFile)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
		return "", "", errors.New("agy_runtime_session_not_regular")
	}
	if st.Size() <= 0 || st.Size() > 64<<10 {
		return "", "", errors.New("agy_runtime_session_size_invalid")
	}
	perm := st.Mode().Perm()
	if perm != 0o600 && perm != 0o644 {
		return "", "", errors.New("agy_runtime_session_mode_unsafe")
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || (uid >= 0 && int(sys.Uid) != uid) {
		return "", "", errors.New("agy_runtime_session_uid_mismatch")
	}
	data, err := os.ReadFile(endpointFile)
	if err != nil {
		return "", "", errors.New("agy_runtime_session_unreadable")
	}
	var meta agyRuntimeSessionMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", "", errors.New("agy_runtime_session_malformed")
	}
	if meta.Pid != pid {
		return "", "", errors.New("agy_runtime_session_pid_mismatch")
	}
	if meta.ConversationID != "" && !strings.EqualFold(strings.TrimSpace(meta.ConversationID), cid) {
		return "", "", errors.New("agy_runtime_session_cid_mismatch")
	}
	if strings.TrimSpace(meta.ProcStart) != "" && strings.TrimSpace(meta.ProcStart) != liveStart {
		return "", "", errors.New("agy_runtime_session_proc_start_mismatch")
	}
	if strings.TrimSpace(meta.BootID) != "" {
		liveBoot := ReadBootID(proc)
		if liveBoot == "" || !strings.EqualFold(strings.TrimSpace(meta.BootID), liveBoot) {
			return "", "", errors.New("agy_runtime_session_boot_id_mismatch")
		}
	}
	inboundTarget := ""
	addr := strings.TrimSpace(meta.LsAddress)
	if addr != "" {
		addr = strings.TrimPrefix(addr, "http://")
		if strings.HasPrefix(addr, "127.0.0.1:") || strings.HasPrefix(addr, "localhost:") {
			portStr := addr[strings.Index(addr, ":")+1:]
			p, perr := strconv.Atoi(portStr)
			if perr != nil || p < 1 || p > 65535 {
				return "", "", errors.New("agy_runtime_session_port_invalid")
			}
			inboundTarget = fmt.Sprintf("http://127.0.0.1:%d", p)
		} else {
			return "", "", errors.New("agy_runtime_session_host_not_loopback")
		}
	} else if meta.Port != 0 || meta.Host != "" {
		if meta.Port < 1 || meta.Port > 65535 || (meta.Host != "127.0.0.1" && meta.Host != "localhost") {
			return "", "", errors.New("agy_runtime_session_host_or_port_invalid")
		}
		inboundTarget = fmt.Sprintf("http://127.0.0.1:%d", meta.Port)
	}
	return cid, inboundTarget, nil
}

func AgyRuntimeSessionForPID(proc Proc, pid, uid int) (string, string) {
	if pid <= 1 {
		return "", ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", ""
	}
	sessionsDir := filepath.Join(home, ".gemini", "antigravity-cli", "runtime", "sessions")
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return "", ""
	}
	var bestCID, bestTarget, bestUpdated string
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		cand := strings.ToLower(strings.TrimSuffix(name, ".json"))
		if !nativeUUID.MatchString(cand) || IsHazard5CID(cand) {
			continue
		}
		cid, target, verr := VerifyAgyRuntimeSession(proc, pid, uid, cand)
		if verr != nil {
			continue
		}
		updated := ""
		if raw, rerr := os.ReadFile(filepath.Join(sessionsDir, name)); rerr == nil {
			var m struct {
				UpdatedAt string `json:"updated_at"`
			}
			if json.Unmarshal(raw, &m) == nil {
				updated = m.UpdatedAt
			}
		}
		if bestCID == "" || updated > bestUpdated || (updated == bestUpdated && cid < bestCID) {
			bestCID = cid
			bestTarget = target
			bestUpdated = updated
		}
	}
	return bestCID, bestTarget
}

func IsAgyProcessArgv(argv []string) bool {
	if len(argv) == 0 || argv[0] == "" {
		return false
	}
	base := filepath.Base(argv[0])
	if base != "agy" && base != "agy-real" && base != "antigravity" && base != "antigravity-cli" {
		fields := strings.Fields(argv[0])
		if len(fields) == 0 {
			return false
		}
		fbase := filepath.Base(fields[0])
		if fbase != "agy" && fbase != "agy-real" && fbase != "antigravity" && fbase != "antigravity-cli" {
			return false
		}
	}
	for _, a := range argv[1:] {
		low := strings.ToLower(strings.TrimSpace(a))
		if strings.HasPrefix(low, "--type=") {
			return false
		}
	}
	return true
}

func IsEligiblePrimaryAgy(argv []string, cid string) bool {
	c := strings.ToLower(strings.TrimSpace(cid))
	if !nativeUUID.MatchString(c) || IsHazard5CID(c) || !IsAgyProcessArgv(argv) {
		return false
	}
	for _, a := range argv {
		low := strings.ToLower(strings.TrimSpace(a))
		if strings.Contains(low, "bg-spare") {
			return false
		}
	}
	for _, a := range argv[1:] {
		low := strings.ToLower(strings.TrimSpace(a))
		switch {
		case low == "-p", low == "--print", strings.HasPrefix(low, "-p="), strings.HasPrefix(low, "--print="):
			return false
		case low == "--headless", low == "mcp", low == "--help", low == "-h", low == "--version", low == "-v":
			return false
		}
	}
	return true
}

func parseMemberMapEntry(name string, m map[string]any, active map[string]bool, excluded map[string]bool) {
	if name == "" {
		if n, ok := m["name"].(string); ok {
			name = n
		}
	}
	name = strings.TrimSpace(name)
	if !ValidSwarmWorkerName(name) {
		return
	}
	if cid, ok := m["conversation_id"].(string); ok && IsHazard5CID(cid) {
		excluded[name] = true
		delete(active, name)
		return
	}
	role, _ := m["role"].(string)
	role = strings.ToLower(strings.TrimSpace(role))
	killed, _ := m["killed"].(bool)
	desiredState, _ := m["desired_state"].(string)
	phase, _ := m["phase"].(string)
	state, _ := m["state"].(string)
	isKilled := killed ||
		strings.EqualFold(strings.TrimSpace(desiredState), "KILLED") ||
		strings.EqualFold(strings.TrimSpace(phase), "KILLED") ||
		strings.EqualFold(strings.TrimSpace(state), "killed")
	if isKilled || (role != "" && role != "worker") {
		excluded[name] = true
		delete(active, name)
		return
	}
	if role == "worker" && !excluded[name] {
		active[name] = true
	}
}

func ingestSwarmMembersDoc(raw []byte, swarmCID string, isPerSwarmFile bool, active map[string]bool, excluded map[string]bool) {
	var arr []map[string]any
	if json.Unmarshal(raw, &arr) == nil {
		if isPerSwarmFile {
			for _, item := range arr {
				parseMemberMapEntry("", item, active, excluded)
			}
		}
		return
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return
	}
	docCID := ""
	for _, k := range []string{"coordinator_cid", "conversation_id", "swarm_cid", "id"} {
		if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
			docCID = strings.ToLower(strings.TrimSpace(v))
			break
		}
	}
	if isPerSwarmFile && (docCID == "" || docCID == swarmCID) {
		if membersRaw, ok := obj["members"]; ok {
			switch mv := membersRaw.(type) {
			case map[string]any:
				for k, v := range mv {
					if m, ok := v.(map[string]any); ok {
						parseMemberMapEntry(k, m, active, excluded)
					}
				}
			case []any:
				for _, v := range mv {
					if m, ok := v.(map[string]any); ok {
						parseMemberMapEntry("", m, active, excluded)
					}
				}
			}
		} else {
			for k, v := range obj {
				if m, ok := v.(map[string]any); ok {
					if _, hasRole := m["role"]; hasRole {
						parseMemberMapEntry(k, m, active, excluded)
					}
				}
			}
		}
	}
	for _, listKey := range []string{"swarms", "boards"} {
		if list, ok := obj[listKey].([]any); ok {
			for _, item := range list {
				if sw, ok := item.(map[string]any); ok {
					b, err := json.Marshal(sw)
					if err == nil {
						ingestSwarmMembersDoc(b, swarmCID, true, active, excluded)
					}
				}
			}
		}
	}
	if hosts, ok := obj["hosts"].(map[string]any); ok {
		for _, hv := range hosts {
			if hmap, ok := hv.(map[string]any); ok {
				b, err := json.Marshal(hmap)
				if err == nil {
					ingestSwarmMembersDoc(b, swarmCID, false, active, excluded)
				}
			}
		}
	}
}

func AgySwarmWorkers(home, swarmCID string) []string {
	cid := strings.ToLower(strings.TrimSpace(swarmCID))
	if !nativeUUID.MatchString(cid) || IsHazard5CID(cid) {
		return nil
	}
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
			return nil
		}
	}
	brainBase := filepath.Join(home, ".gemini", "antigravity-cli", "brain", cid)
	perSwarmFiles := []string{
		filepath.Join(brainBase, "swarm", "members.json"),
		filepath.Join(brainBase, ".system_generated", "swarm", "members.json"),
		filepath.Join(brainBase, "swarm", "members"),
		filepath.Join(brainBase, ".system_generated", "swarm", "members"),
		filepath.Join(brainBase, "swarm", "remote_board.json"),
		filepath.Join(brainBase, ".system_generated", "swarm", "remote_board.json"),
	}
	active := make(map[string]bool)
	excluded := make(map[string]bool)
	for _, p := range perSwarmFiles {
		st, err := os.Lstat(p)
		if err != nil || !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 || st.Size() <= 0 || st.Size() > 1<<20 {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		ingestSwarmMembersDoc(raw, cid, true, active, excluded)
	}
	globalRB := filepath.Join(home, ".local", "state", "agy-sixhost-swarm", "remote_board.json")
	if st, err := os.Lstat(globalRB); err == nil && st.Mode().IsRegular() && st.Mode()&os.ModeSymlink == 0 && st.Size() > 0 && st.Size() <= 2<<20 {
		if raw, err := os.ReadFile(globalRB); err == nil {
			ingestSwarmMembersDoc(raw, cid, false, active, excluded)
		}
	}
	if len(active) == 0 {
		return nil
	}
	out := make([]string, 0, len(active))
	for w := range active {
		if !excluded[w] {
			out = append(out, w)
		}
	}
	sort.Strings(out)
	return out
}

func IsSwarmWorkerKilled(home, swarmCID, worker string) bool {
	cid := strings.ToLower(strings.TrimSpace(swarmCID))
	w := strings.TrimSpace(worker)
	if !nativeUUID.MatchString(cid) || IsHazard5CID(cid) || !ValidSwarmWorkerName(w) {
		return true
	}
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
			return false
		}
	}
	brainBase := filepath.Join(home, ".gemini", "antigravity-cli", "brain", cid)
	perSwarmFiles := []string{
		filepath.Join(brainBase, "swarm", "members.json"),
		filepath.Join(brainBase, ".system_generated", "swarm", "members.json"),
		filepath.Join(brainBase, "swarm", "members"),
		filepath.Join(brainBase, ".system_generated", "swarm", "members"),
		filepath.Join(brainBase, "swarm", "remote_board.json"),
		filepath.Join(brainBase, ".system_generated", "swarm", "remote_board.json"),
	}
	active := make(map[string]bool)
	excluded := make(map[string]bool)
	for _, p := range perSwarmFiles {
		st, err := os.Lstat(p)
		if err != nil || !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 || st.Size() <= 0 || st.Size() > 1<<20 {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		ingestSwarmMembersDoc(raw, cid, true, active, excluded)
	}
	return excluded[w]
}

func Agy(opts AgyOptions, now time.Time) (live []Local, skipped []Skipped, err error) {
	proc := opts.Proc
	if proc.Root == "" {
		proc.Root = "/proc"
	}
	comms := opts.Comm
	customComms := len(comms) > 0
	if !customComms {
		comms = []string{"agy-real", "agy", "antigravity", "antigravity-cli"}
	}
	pids, err := proc.Pids()
	if err != nil {
		return nil, nil, fmt.Errorf("agy scan: %w", err)
	}
	uid := os.Getuid()
	home, _ := os.UserHomeDir()
	for _, pid := range pids {
		argv, aerr := proc.Cmdline(pid)
		if aerr != nil || len(argv) == 0 || argv[0] == "" {
			continue
		}
		base := filepath.Base(argv[0])
		if !contains(comms, base) {
			continue
		}
		if !customComms && !IsAgyProcessArgv(argv) {
			continue
		}
		cid := AgyPresenceUUID(proc, pid)
		if cid != "" && IsHazard5CID(cid) {
			continue
		}
		identity := "process_only; logical_thread_unknown"
		nameSrc := "pid"
		inboundTarget := ""
		inbound := InboundUnknown
		inboundReason := ReasonAgyNoInbound

		if cid != "" {
			nameSrc = "presence"
			if nativeUUID.MatchString(cid) {
				identity = "native_presence_lock"
			}
			if _, rtarget, verr := VerifyAgyRuntimeSession(proc, pid, uid, cid); verr == nil && rtarget != "" {
				inbound = InboundHTTP
				inboundTarget = rtarget
				inboundReason = ""
			}
		} else {
			rcid, rtarget := AgyRuntimeSessionForPID(proc, pid, uid)
			if rcid != "" {
				cid = rcid
				nameSrc = "runtime_session"
				identity = "native_runtime_session"
				if rtarget != "" {
					inbound = InboundHTTP
					inboundTarget = rtarget
					inboundReason = ""
				}
			}
		}
		if base != "agy-real" && cid == "" {
			continue
		}
		if cid != "" && !IsEligiblePrimaryAgy(argv, cid) {
			continue
		}
		start, serr := proc.StartTime(pid)
		if serr != nil {
			skipped = append(skipped, Skipped{Source: "/proc/" + strconv.Itoa(pid), Reason: "starttime UNKNOWN: " + serr.Error()})
			continue
		}
		cwd, _ := proc.Cwd(pid)
		pane, paneName := paneFor(proc, pid, opts.Panes)
		inbox := InboxNone
		name := "agy-" + strconv.Itoa(pid)
		if cid != "" && len(cid) >= 8 {
			name = "agy-" + cid[:8]
		}
		if pane != "" {
			inbox = InboxTmux
			nameSrc = "tmux"
			name = paneName
		}
		processID := fmt.Sprintf("agy:%s:%d:%s", opts.Host, pid, start)
		sessionID := processID
		threadID := ""
		if cid != "" {
			sessionID = fmt.Sprintf("agy:%s:%s", opts.Host, cid)
			if nativeUUID.MatchString(cid) {
				threadID = strings.ToLower(cid)
			}
		}

		live = append(live, Local{
			Session: Session{
				SessionID:      sessionID,
				ThreadID:       threadID,
				IdentitySource: identity,
				ProcessID:      processID,
				Name:           name,
				NameSource:     nameSrc,
				Tool:           ToolAgy,
				Cwd:            cwd,
				PID:            pid,
				ProcStart:      start,
				Tmux:           pane,
				Inbox:          inbox,
				Inbound:        inbound,
				InboundTarget:  inboundTarget,
				InboundReason:  inboundReason,
				SeenAt:         now,
			},
			PaneTarget: pane,
		})

		if threadID != "" {
			for _, worker := range AgySwarmWorkers(home, threadID) {
				vThread := threadID + ":" + worker
				vSessionID := fmt.Sprintf("agy:%s:%s", opts.Host, vThread)
				vName := "agy-" + threadID[:8] + ":" + worker
				live = append(live, Local{
					Session: Session{
						SessionID:      vSessionID,
						ThreadID:       vThread,
						ParentThreadID: threadID,
						TargetWorker:   worker,
						IdentitySource: "native_swarm_member",
						ProcessID:      processID,
						Name:           vName,
						NameSource:     "swarm_member",
						Tool:           ToolAgy,
						Cwd:            cwd,
						PID:            pid,
						ProcStart:      start,
						Tmux:           pane,
						Inbox:          inbox,
						Inbound:        inbound,
						InboundTarget:  inboundTarget,
						InboundReason:  inboundReason,
						SeenAt:         now,
					},
					PaneTarget: pane,
				})
			}
		}
	}
	return live, skipped, nil
}

func AgyPresenceUUID(proc Proc, pid int) string {
	fdDir := filepath.Join(proc.Root, strconv.Itoa(pid), "fd")
	ents, err := os.ReadDir(fdDir)
	if err != nil {
		return ""
	}
	for _, e := range ents {
		target, lerr := os.Readlink(filepath.Join(fdDir, e.Name()))
		if lerr != nil {
			continue
		}
		target = strings.TrimSuffix(target, " (deleted)")
		if !strings.Contains(target, "/presence/") || !strings.HasSuffix(target, ".lock") {
			continue
		}
		base := filepath.Base(target)
		uuid := strings.TrimSuffix(base, ".lock")
		if uuid != "" {
			return uuid
		}
	}
	return ""
}
