package discover

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SelfSession walks the parent chain for a Claude session registry row so a
// `fleet-mesh send` run from inside a session is attributed to it.
func SelfSession(registryDir string) (sessionID, name string) {
	return SelfSessionFrom(registryDir, Proc{Root: "/proc"}, os.Getpid())
}

func SelfSessionFrom(registryDir string, proc Proc, startPID int) (sessionID, name string) {
	if registryDir == "" {
		home, _ := os.UserHomeDir()
		registryDir = filepath.Join(home, ".claude", "sessions")
	}
	if proc.Root == "" {
		proc.Root = "/proc"
	}
	pid := startPID
	for hops := 0; hops < 16 && pid > 1; hops++ {
		b, err := os.ReadFile(filepath.Join(registryDir, fmt.Sprintf("%d.json", pid)))
		if err == nil {
			var row struct {
				SessionID string `json:"sessionId"`
				Name      string `json:"name"`
			}
			if json.Unmarshal(b, &row) == nil && row.SessionID != "" {
				n := row.Name
				if n == "" {
					n = fmt.Sprintf("pid-%d", pid)
				}
				return row.SessionID, n
			}
		}
		if argv, aerr := proc.Cmdline(pid); aerr == nil && len(argv) > 0 {
			base := filepath.Base(argv[0])
			if base == "agy-real" || base == "agy" {
				if cid := AgyPresenceUUID(proc, pid); nativeUUID.MatchString(cid) {
					id := strings.ToLower(cid)
					return id, "agy-" + id[:8]
				}
			}
		}
		pp, err := proc.PPID(pid)
		if err != nil {
			break
		}
		pid = pp
	}
	host, _ := os.Hostname()
	user := os.Getenv("USER")
	if user == "" {
		user = "cli"
	}
	return fmt.Sprintf("cli:%s:%d", ShortHost(host), startPID), user
}
