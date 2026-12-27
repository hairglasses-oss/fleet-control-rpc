package relay

import (
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

type DiscoverySnapshot struct {
	Generation  uint64      `json:"generation"`
	Source      string      `json:"source"`
	State       string      `json:"state"`
	ObservedAt  time.Time   `json:"observed_at"`
	StaleAfterS int64       `json:"stale_after_s"`
	Issues      []ScanIssue `json:"issues,omitempty"`
}

type sessionsSnapshot struct {
	discover.Report
	Discovery DiscoverySnapshot `json:"discovery"`
}

func discoverySnapshot(rep discover.Report, now time.Time, every time.Duration) DiscoverySnapshot {
	window := 3 * every
	if window < 30*time.Second {
		window = 30 * time.Second
	}
	scan := DiagnoseScan(rep, now, window)
	for _, skipped := range rep.Skipped {
		for _, prefix := range []string{"unreadable:", "not json:", "missing sessionId or pid", "filename pid ", "no procStart;", "liveness UNKNOWN:", "starttime UNKNOWN:"} {
			if strings.HasPrefix(skipped.Reason, prefix) {
				scan.Issues = append(scan.Issues, ScanIssue{Provider: "unknown", Phase: "discovery", Code: "source_unavailable", At: rep.ObservedAt})
				if scan.State == "success" {
					scan.State = "partial"
				}
				break
			}
		}
	}
	if len(scan.Issues) > 16 {
		scan.Issues = scan.Issues[:16]
	}
	return DiscoverySnapshot{Source: "local_discovery_cache", State: scan.State, Issues: scan.Issues,
		ObservedAt: rep.ObservedAt, StaleAfterS: int64(window / time.Second)}
}

func (r *Relay) sessionSnapshot() sessionsSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	snapshot := discoverySnapshot(r.report, time.Now(), time.Duration(r.cfg.DiscoverEvery))
	snapshot.Generation = r.generation
	return sessionsSnapshot{Report: r.report, Discovery: snapshot}
}

func (r *Relay) hostMatchesSelf(candidate string) bool {
	c := strings.TrimSpace(candidate)
	if c == "" {
		return false
	}
	if strings.EqualFold(c, r.cfg.Host) || (r.cfg.Hid != "" && strings.EqualFold(c, r.cfg.Hid)) {
		return true
	}
	for _, al := range expandFleetAliases([]string{r.cfg.Host, r.cfg.Hid}) {
		if strings.EqualFold(c, al) {
			return true
		}
	}
	return false
}

func (r *Relay) virtualWorkerHits(parentCID, worker string) []discover.Local {
	if discover.IsSwarmWorkerKilled("", parentCID, worker) {
		return nil
	}
	wantThread := parentCID + ":" + worker
	var hits []discover.Local
	for _, local := range r.locals {
		if local.Tool != discover.ToolAgy || !local.MailboxEnabled {
			continue
		}
		if strings.EqualFold(local.ThreadID, wantThread) {
			cp := local
			cp.ParentThreadID = parentCID
			cp.TargetWorker = worker
			hits = append(hits, cp)
		}
	}
	if len(hits) > 0 {
		return hits
	}
	for _, local := range r.locals {
		if local.Tool != discover.ToolAgy || !local.MailboxEnabled || local.ParentThreadID != "" || local.ThreadID == "" || local.SessionID != local.ThreadID {
			continue
		}
		if strings.EqualFold(local.ThreadID, parentCID) {
			cp := local
			cp.ParentThreadID = parentCID
			cp.TargetWorker = worker
			hits = append(hits, cp)
		}
	}
	return hits
}

func (r *Relay) agyAliasHits(target string) []discover.Local {
	if parentCID, worker, ok := discover.ParseVirtualSwarmWorker(target, ""); ok {
		return r.virtualWorkerHits(parentCID, worker)
	}
	parts := strings.Split(target, ":")
	if len(parts) != 3 && len(parts) != 4 || parts[0] != "agy" || !r.hostMatchesSelf(parts[1]) {
		return nil
	}
	if len(parts) == 4 {
		if parentCID, worker, ok := discover.ParseVirtualSwarmWorker(parts[2]+":"+parts[3], ""); ok {
			return r.virtualWorkerHits(parentCID, worker)
		}
	}
	var hits []discover.Local
	for _, local := range r.locals {
		if local.Tool != discover.ToolAgy || !local.MailboxEnabled || local.ParentThreadID != "" || local.ThreadID == "" || local.SessionID != local.ThreadID {
			continue
		}
		if len(parts) == 3 {
			if strings.EqualFold(local.ThreadID, parts[2]) {
				hits = append(hits, local)
			}
			continue
		}
		pid, err := strconv.Atoi(parts[2])
		if err == nil && pid > 1 && local.PID == pid && local.ProcStart != "" && local.ProcStart == parts[3] {
			hits = append(hits, local)
		}
	}
	return hits
}

func (r *Relay) sourceQualifiedForVerified(in Inbound) bool {
	if !r.hostMatchesSelf(in.FromHost) {
		return true
	}
	r.mu.RLock()
	var source discover.Local
	found := false
	for _, local := range r.locals {
		if local.SessionID == in.FromSession {
			source, found = local, true
			break
		}
	}
	r.mu.RUnlock()
	return found && r.replyMailboxReady(source, in.FromSession)
}

func (r *Relay) resolveTarget(target string) (discover.Local, string, DiscoverySnapshot) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	snapshot := discoverySnapshot(r.report, time.Now(), time.Duration(r.cfg.DiscoverEvery))
	snapshot.Generation = r.generation
	clean := strings.TrimSpace(target)
	if strings.HasPrefix(clean, "@") {
		clean = strings.TrimPrefix(clean, "@")
		if hostPart, rest, hasSlash := strings.Cut(clean, "/"); hasSlash {
			if !r.hostMatchesSelf(hostPart) {
				return discover.Local{}, "NO_SESSION", snapshot
			}
			clean = rest
		}
	} else if hostPart, rest, hasSlash := strings.Cut(clean, "/"); hasSlash && r.hostMatchesSelf(hostPart) {
		clean = rest
	}
	if discover.IsHazard5CID(clean) {
		return discover.Local{}, "HAZARD5", snapshot
	}
	var hits []discover.Local
	for _, local := range r.locals {
		if local.SessionID == clean {
			hits = append(hits, local)
		}
	}
	if len(hits) == 0 {
		hits = r.agyAliasHits(clean)
	}
	if len(hits) == 0 {
		for _, session := range r.report.Sessions {
			if session.SessionID == clean {
				return discover.Local{}, "UNKNOWN", snapshot
			}
		}
		for _, local := range r.locals {
			if local.Name == clean {
				hits = append(hits, local)
			}
		}
	}
	if len(hits) > 1 {
		return discover.Local{}, "AMBIGUOUS", snapshot
	}
	if len(hits) == 1 {
		if snapshot.State == "stale" || snapshot.State == "unknown" {
			return discover.Local{}, "UNKNOWN", snapshot
		}
		return hits[0], "", snapshot
	}
	for _, session := range r.report.Sessions {
		if session.SessionID == clean || session.Name == clean {
			return discover.Local{}, "UNKNOWN", snapshot
		}
	}
	if snapshot.State != "success" {
		return discover.Local{}, "UNKNOWN", snapshot
	}
	return discover.Local{}, "NO_SESSION", snapshot
}
