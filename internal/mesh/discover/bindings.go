package discover

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type ProviderBinding struct {
	Provider       string `json:"provider"`
	ThreadID       string `json:"thread_id"`
	ParentThreadID string `json:"parent_thread_id,omitempty"`
	TargetWorker   string `json:"target_worker,omitempty"`
	PID            int    `json:"pid"`
	ProcStart      string `json:"proc_start"`
	MailboxConsent bool   `json:"mailbox_consent"`
}
type ProviderBindings struct {
	Schema     string            `json:"schema"`
	Host       string            `json:"host"`
	ExpiresAt  time.Time         `json:"expires_at,omitempty"`
	ObservedAt time.Time         `json:"observed_at"`
	Source     string            `json:"source"`
	Bindings   []ProviderBinding `json:"bindings"`
}

func IsNativeClaudeProcess(proc Proc, pid int, argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	isName := func(s string) bool {
		b := filepath.Base(s)
		return b == "claude" || b == "claude-real"
	}
	if isName(argv[0]) {
		return true
	}
	if f := strings.Fields(argv[0]); len(f) > 1 && isName(f[0]) {
		return true
	}
	root := proc.Root
	if root == "" {
		root = "/proc"
	}
	target, err := os.Readlink(filepath.Join(root, strconv.Itoa(pid), "exe"))
	if err != nil {
		return false
	}
	target = strings.TrimSuffix(target, " (deleted)")
	dir := filepath.Dir(target)
	return filepath.Base(dir) == "versions" && filepath.Base(filepath.Dir(dir)) == "claude"
}

func validBindingThread(v ProviderBinding) bool {
	if IsHazard5CID(v.ThreadID) || IsHazard5CID(v.ParentThreadID) {
		return false
	}
	if v.ParentThreadID == "" {
		return nativeUUID.MatchString(v.ThreadID)
	}
	if v.Provider != ToolAgy {
		return false
	}
	parent, worker, ok := ParseVirtualSwarmWorker(v.ThreadID, v.ParentThreadID)
	if !ok || parent != v.ParentThreadID {
		return false
	}
	if v.TargetWorker != "" && v.TargetWorker != worker {
		return false
	}
	return true
}

func BindNativeOwners(path, host string, proc Proc, now time.Time, locals []Local) ([]Local, error) {
	if path == "" {
		return locals, nil
	}
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return locals, nil
	}
	if err != nil {
		return locals, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 || fi.Size() > 1<<20 {
		return locals, errors.New("provider binding metadata must be private regular bounded file")
	}
	f, err := os.Open(path)
	if err != nil {
		return locals, err
	}
	defer f.Close()
	var b ProviderBindings
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&b) != nil {
		return locals, errors.New("provider binding metadata malformed")
	}
	if b.Schema != "fleet.provider-bindings.v1" || b.Host != host || b.Source != "native-session-owner" || b.ObservedAt.IsZero() || b.ObservedAt.After(now) {
		return locals, errors.New("provider binding metadata stale or wrong owner/host")
	}
	if len(b.Bindings) == 0 {
		if !b.ExpiresAt.IsZero() && (!b.ExpiresAt.After(b.ObservedAt) || b.ExpiresAt.Sub(b.ObservedAt) > 15*time.Minute) {
			return locals, errors.New("native binding evidence expired or invalid")
		}
		return locals, nil
	}
	if now.Sub(b.ObservedAt) > 15*time.Minute {
		return locals, errors.New("provider binding metadata stale or wrong owner/host")
	}
	if !b.ExpiresAt.IsZero() && (!b.ExpiresAt.After(now) || !b.ExpiresAt.After(b.ObservedAt) || b.ExpiresAt.Sub(b.ObservedAt) > 15*time.Minute) {
		return locals, errors.New("native binding evidence expired or invalid")
	}
	seen := map[string]bool{}
	for _, v := range b.Bindings {
		if !validBindingThread(v) || v.PID <= 1 || v.ProcStart == "" || seen[v.ThreadID] {
			return locals, errors.New("provider binding invalid or duplicate logical thread")
		}
		seen[v.ThreadID] = true
	}
	locals = append([]Local(nil), locals...)
	for _, v := range b.Bindings {
		start, err := proc.StartTime(v.PID)
		if err != nil || start != v.ProcStart {
			continue
		}
		argv, err := proc.Cmdline(v.PID)
		if err != nil || len(argv) == 0 {
			continue
		}
		base := filepath.Base(argv[0])
		valid := false
		switch v.Provider {
		case ToolCodex:
			valid = (base == "codex" || base == "codex-real") && (!skipCodexWrappers(argv) || (len(argv) > 1 && argv[1] == "app-server"))
		case ToolClaude:
			valid = IsNativeClaudeProcess(proc, v.PID, argv)
		case ToolAgy:
			valid = IsAgyProcessArgv(argv)
		case "cline":
			valid = base == "cline" || base == "cline-real"
		}
		if !valid {
			continue
		}
		if v.ParentThreadID != "" {
			_, worker, _ := ParseVirtualSwarmWorker(v.ThreadID, v.ParentThreadID)
			if v.TargetWorker != "" {
				worker = v.TargetWorker
			}
			found := false
			parentInbound := ""
			parentInboundTarget := ""
			for i := range locals {
				if locals[i].PID == v.PID && locals[i].Tool == v.Provider && locals[i].ParentThreadID == "" && locals[i].ThreadID == v.ParentThreadID {
					parentInbound = locals[i].Inbound
					parentInboundTarget = locals[i].InboundTarget
				}
				if locals[i].PID == v.PID && locals[i].Tool == v.Provider && locals[i].ThreadID == v.ThreadID {
					locals[i].SessionID = v.ThreadID
					locals[i].ParentThreadID = v.ParentThreadID
					locals[i].TargetWorker = worker
					locals[i].IdentitySource = "native_owner_pid_start"
					locals[i].MailboxEnabled = v.MailboxConsent
					found = true
				}
			}
			if !found {
				cwd, _ := proc.Cwd(v.PID)
				locals = append(locals, Local{Session: Session{
					SessionID:      v.ThreadID,
					ThreadID:       v.ThreadID,
					ParentThreadID: v.ParentThreadID,
					TargetWorker:   worker,
					IdentitySource: "native_owner_pid_start",
					Tool:           v.Provider,
					PID:            v.PID,
					ProcStart:      start,
					Cwd:            cwd,
					Name:           v.ThreadID,
					NameSource:     "native_owner",
					Inbox:          InboxNone,
					Inbound:        parentInbound,
					InboundTarget:  parentInboundTarget,
					SeenAt:         now,
					MailboxEnabled: v.MailboxConsent,
				}})
			}
			continue
		}
		found := false
		for i := range locals {
			if locals[i].PID == v.PID && locals[i].Tool == v.Provider && locals[i].ParentThreadID == "" && (locals[i].ThreadID == "" || locals[i].ThreadID == v.ThreadID) {
				locals[i].ThreadID = v.ThreadID
				locals[i].SessionID = v.ThreadID
				locals[i].IdentitySource = "native_owner_pid_start"
				locals[i].MailboxEnabled = v.MailboxConsent
				found = true
				break
			}
		}
		if !found {
			cwd, _ := proc.Cwd(v.PID)
			locals = append(locals, Local{Session: Session{SessionID: v.ThreadID, ThreadID: v.ThreadID, IdentitySource: "native_owner_pid_start", Tool: v.Provider, PID: v.PID, ProcStart: start, Cwd: cwd, Name: v.ThreadID, NameSource: "native_owner", Inbox: InboxNone, SeenAt: now, MailboxEnabled: v.MailboxConsent}})
		}
		if v.Provider == ToolAgy {
			for i := range locals {
				if locals[i].PID == v.PID && locals[i].Tool == ToolAgy && locals[i].ParentThreadID == v.ThreadID {
					locals[i].SessionID = locals[i].ThreadID
					locals[i].IdentitySource = "native_owner_pid_start"
					locals[i].MailboxEnabled = v.MailboxConsent
				}
			}
		}
	}
	return locals, nil
}
