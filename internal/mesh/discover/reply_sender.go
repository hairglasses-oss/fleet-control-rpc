package discover

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var errReplySenderUnavailable = errors.New("reply_sender_identity_unavailable")
var errSharedThreadIdentity = errors.New("shared_thread_identity_unavailable")

func IsNativeSessionID(id string) bool {
	return nativeUUID.MatchString(id) && !IsHazard5CID(id)
}

func ReplySender(bindingsPath, host string) (string, error) {
	return replySenderFrom(bindingsPath, host, Proc{Root: "/proc"}, os.Getpid(), time.Now())
}

func replySenderFrom(bindingsPath, host string, proc Proc, pid int, now time.Time) (string, error) {
	locals, err := BindNativeOwners(bindingsPath, host, proc, now, nil)
	if err != nil {
		return "", errReplySenderUnavailable
	}
	for hops := 0; hops < 32 && pid > 1; hops++ {
		argv, err := proc.Cmdline(pid)
		if err != nil || len(argv) == 0 {
			break
		}
		var owner *Local
		for i := range locals {
			if locals[i].PID == pid {
				if owner != nil {
					return "", errSharedThreadIdentity
				}
				owner = &locals[i]
			}
		}
		base := filepath.Base(argv[0])
		if base == "codex" || base == "codex-real" {
			for _, arg := range argv[1:] {
				if arg == "agents" || arg == "app-server" {
					return "", errSharedThreadIdentity
				}
			}
			if owner == nil || !replyStandaloneCodex(argv[1:], owner.ThreadID) {
				break
			}
			if thread := os.Getenv("CODEX_THREAD_ID"); thread != "" && thread != owner.ThreadID {
				break
			}
		} else if !IsNativeClaudeProcess(proc, pid, argv) {
			if owner != nil || IsAgyProcessArgv(argv) || base == "cline" || base == "cline-real" {
				break
			}
			pid, err = proc.PPID(pid)
			if err != nil {
				break
			}
			continue
		}
		if owner == nil || !owner.MailboxEnabled || owner.ParentThreadID != "" {
			break
		}
		live, err := proc.Alive(pid, owner.ProcStart)
		if err == nil && live {
			return owner.ThreadID, nil
		}
		break
	}
	return "", errReplySenderUnavailable
}

func replyStandaloneCodex(args []string, id string) bool {
	resumed := false
	for i := 0; i < len(args); i++ {
		arg, value, inline := strings.Cut(args[i], "=")
		switch arg {
		case "-c", "--config", "-m", "--model", "-p", "--profile", "-s", "--sandbox", "-a", "--ask-for-approval", "-C", "--cd", "--add-dir", "--enable", "--disable", "-i", "--image", "--local-provider", "--service-tier":
			if inline {
				if value == "" {
					return false
				}
			} else {
				i++
				if i >= len(args) {
					return false
				}
			}
		case "--search", "--oss", "--full-auto", "--no-alt-screen", "--dangerously-bypass-hook-trust", "--dangerously-bypass-approvals-and-sandbox":
			if inline {
				return false
			}
		case "resume":
			i++
			if inline || resumed || i >= len(args) || args[i] != id {
				return false
			}
			resumed = true
		default:
			return false
		}
	}
	return true
}
