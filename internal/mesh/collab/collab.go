package collab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh"
)

var psiMissOnce, allocMissOnce sync.Once

var bannedCIDPrefixes = []string{
	"deadc1d1",
	"deadc1d2",
	"deadc1d3",
	"deadc1d4",
}

var defaultScopes = []string{
	"scope-a",
	"scope-b",
	"secrets",
	"ralph",
	"cloud",
	"psi",
	"tui",
	"mcp",
}

// EnvScopeKeywords adds scope keywords for a deployment: a JSON object mapping
// a scope id to extra keywords, for example {"scope-a":["my-project"]}. The
// built-in table below is generic. A value that does not parse is ignored,
// since keywords only rank peers and never grant or refuse a route.
const EnvScopeKeywords = "FLEET_COLLAB_SCOPE_KEYWORDS"

func scopeKeywordsFor(scope string) []string {
	kws := scopeKeywords[scope]
	var extra map[string][]string
	if raw := strings.TrimSpace(os.Getenv(EnvScopeKeywords)); raw != "" && json.Unmarshal([]byte(raw), &extra) == nil {
		for _, kw := range extra[scope] {
			if kw = strings.ToLower(strings.TrimSpace(kw)); kw != "" {
				kws = append(append([]string(nil), kws...), kw)
			}
		}
	}
	return kws
}

var scopeKeywords = map[string][]string{
	"scope-a": {"scope-a", "alpha-swarm"},
	"scope-b": {"scope-b", "bandit", "yield", "prober"},
	"secrets": {"secrets", "sops", "age", "vault", "sealed-tmpfs"},
	"ralph":   {"ralph", "rsi", "fix_plan", "ratchet"},
	"cloud":   {"gcp", "spot", "example-gcp-project", "burst", "cloud"},
	"psi":     {"psi", "density", "governor", "alloc", "telemetry"},
	"tui":     {"tui", "terminal", "ghostty", "parity"},
	"mcp":     {"mcp", "fleet-mesh", "stdio", "jsonrpc"},
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(csrf[_-]?token|csrf|xsrf[_-]?token|bearer|session[_-]?token|api[_-]?key|secret[_-]?key|password|receipt)\s*[:=]\s*[^\s,;]+`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{12,}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{16,}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9_]{16,}\b`),
	regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Z]{20,}`),
}

type AgentCandidate struct {
	Host           string `json:"host"`
	SessionID      string `json:"session_id"`
	Name           string `json:"name"`
	Tool           string `json:"tool"`
	Status         string `json:"status"`
	ProcessID      string `json:"process_id"`
	Inbound        string `json:"inbound"`
	MailboxEnabled bool   `json:"mailbox_enabled"`
	ThreadID       string `json:"thread_id,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	Address        string `json:"address,omitempty"`
}

const WorkloadReadinessUnknown = "unknown"

type MatchedPeer struct {
	WorkloadReadiness string `json:"workload_readiness"`
	Host              string `json:"host"`
	PID               string `json:"pid"`
	SessionID         string `json:"session_id"`
	CID8              string `json:"cid8"`
	Tool              string `json:"tool"`
	Name              string `json:"name"`
	Role              string `json:"role"`
	Transport         string `json:"transport"`
	ScopeCategory     string `json:"scope_category"`
	Score             int    `json:"score"`
	Inbound           string `json:"inbound"`
	MailboxEnabled    bool   `json:"mailbox_enabled"`
	Eligible          bool   `json:"eligible"`
	RefusalReason     string `json:"refusal_reason,omitempty"`
	Address           string `json:"address"`
}

type RefusedPeer struct {
	Host      string `json:"host"`
	SessionID string `json:"session_id"`
	CID8      string `json:"cid8"`
	Reason    string `json:"reason"`
}

type MatchPeersResult struct {
	WindowPT       string        `json:"window_pt"`
	OvernightOpen  bool          `json:"overnight_open"`
	Peers          []MatchedPeer `json:"peers"`
	RefusedHazard5 []RefusedPeer `json:"refused_hazard5"`
}

type HostCapacity struct {
	Host          string   `json:"host"`
	Role          string   `json:"role"`
	Transport     string   `json:"transport"`
	CPUSome       float64  `json:"cpu_some"`
	MemSome       float64  `json:"mem_some"`
	IOSome        float64  `json:"io_some"`
	MemAvailGiB   float64  `json:"mem_avail_gib,omitempty"`
	MemAvailPct   *float64 `json:"mem_avail_pct,omitempty"`
	AllocMode     string   `json:"alloc_mode,omitempty"`
	Eligible      bool     `json:"eligible"`
	Score         int      `json:"score"`
	RefusalReason string   `json:"refusal_reason,omitempty"`
}

type LaneSpec struct {
	ID            string   `json:"id"`
	Repo          string   `json:"repo"`
	Paths         []string `json:"paths"`
	ScopeCategory string   `json:"scope_category,omitempty"`
	TargetHost    string   `json:"target_host,omitempty"`
	TargetSession string   `json:"target_session,omitempty"`
	TestCmd       string   `json:"test_cmd,omitempty"`
	Summary       string   `json:"summary,omitempty"`
}

type ProposedLane struct {
	ID            string   `json:"id"`
	Repo          string   `json:"repo"`
	Paths         []string `json:"paths"`
	ScopeCategory string   `json:"scope_category"`
	TargetHost    string   `json:"target_host,omitempty"`
	TargetSession string   `json:"target_session,omitempty"`
	Tier1Verdict  string   `json:"tier1_verdict"`
	Tier1Detail   string   `json:"tier1_detail,omitempty"`
	Transport     string   `json:"transport,omitempty"`
	AutoSend      bool     `json:"auto_send"`
	Eligible      bool     `json:"eligible"`
	RefusalReason string   `json:"refusal_reason,omitempty"`
	Body          string   `json:"body,omitempty"`
}

type ProposeLanesResult struct {
	Tier1Checked bool           `json:"tier1_checked"`
	ClearCount   int            `json:"clear_count"`
	RefusedCount int            `json:"refused_count"`
	Lanes        []ProposedLane `json:"lanes"`
}

type DeliveryReceipt struct {
	LaneID            string `json:"lane_id,omitempty"`
	MsgID             string `json:"msg_id"`
	Target            string `json:"target"`
	Host              string `json:"host"`
	Transport         string `json:"transport"`
	Queued            bool   `json:"queued"`
	Delivered         bool   `json:"delivered"`
	Read              bool   `json:"read"`
	ClaimedOrVerified bool   `json:"claimed_or_verified"`
	WeakestState      string `json:"weakest_state"`
	Error             string `json:"error,omitempty"`
	UpdatedAt         string `json:"updated_at"`
}

type SelfOrganizeResult struct {
	ReadinessDeferred int               `json:"readiness_deferred"`
	Apply             bool              `json:"apply"`
	WindowPT          string            `json:"window_pt"`
	OvernightOpen     bool              `json:"overnight_open"`
	Hosts             []HostCapacity    `json:"hosts"`
	RecruitedPeers    []MatchedPeer     `json:"recruited_peers"`
	RefusedHazard5    []RefusedPeer     `json:"refused_hazard5"`
	Lanes             []ProposedLane    `json:"lanes,omitempty"`
	Receipts          []DeliveryReceipt `json:"receipts"`
}

type VerifyReceiptsResult struct {
	WeakestState string            `json:"weakest_state"`
	Count        int               `json:"count"`
	Receipts     []DeliveryReceipt `json:"receipts"`
}

type ConflictChecker func(ctx context.Context, repo string, paths []string) (bool, string, error)
type SenderFunc func(ctx context.Context, target, body string) (string, bool, error)
type AGYWakeFunc func(ctx context.Context, host, cid, body string) (string, error)
type GCloudSpotLister func(ctx context.Context) ([]HostCapacity, error)

type Service struct {
	RequireKnownWorkloadReadiness bool
	Now                           func() time.Time
	StateDir                      string
	PSIPath                       string
	AllocPath                     string
	ConflictCheck                 ConflictChecker
	Send                          SenderFunc
	WakeAGY                       AGYWakeFunc
	ListSpotHosts                 GCloudSpotLister
}

func NewService() *Service {
	home, _ := os.UserHomeDir()
	return &Service{
		Now:           time.Now,
		StateDir:      filepath.Join(home, ".local", "state", "fleet-mesh"),
		PSIPath:       filepath.Join(home, ".local", "state", "hg-psi", "fleet", "latest.json"),
		AllocPath:     filepath.Join(home, ".local", "state", "hg-alloc", "alloc.json"),
		ConflictCheck: DefaultTier1ConflictCheck,
		WakeAGY:       DefaultAGYWake,
		ListSpotHosts: DefaultGCloudSpotHosts,
	}
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func IsBannedCID(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	if low == "" {
		return false
	}
	for _, p := range bannedCIDPrefixes {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

func CID8(id string) string {
	s := strings.TrimSpace(id)
	if len(s) <= 8 {
		return s
	}
	return s[:8]
}

func IsAssociateOvernightOpen(now time.Time) (bool, string) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		loc = time.FixedZone("PST", -8*3600)
	}
	pt := now.In(loc)
	hour := pt.Hour()
	open := hour >= 0 && hour < 8
	label := fmt.Sprintf("%02d:%02d %s (00:00-08:00 America/Los_Angeles CLOSED)", pt.Hour(), pt.Minute(), pt.Format("MST"))
	if open {
		label = fmt.Sprintf("%02d:%02d %s (00:00-08:00 America/Los_Angeles OPEN)", pt.Hour(), pt.Minute(), pt.Format("MST"))
	}
	return open, label
}

func CanonicalHostAndRole(raw string) (string, string) {
	h := strings.ToLower(strings.TrimSpace(raw))
	if h == "" {
		return "", mesh.RoleUnknown
	}
	if strings.HasPrefix(h, "cloud-") || strings.HasPrefix(h, "spot-") {
		return h, "gcp_spot"
	}
	return mesh.ClassifyHost(h)
}

func hostEligibleForCollab(host string, includeOvernight bool, now time.Time) (canon, role, transport string, eligible bool, reason string) {
	canon, role = CanonicalHostAndRole(host)
	open, _ := IsAssociateOvernightOpen(now)
	switch role {
	case mesh.RoleStudio:
		return canon, role, mesh.TransportPeerMail, true, ""
	case "gcp_spot":
		return canon, role, "ssh_spot", true, ""
	case mesh.RoleAssociateConsented:
		if !includeOvernight {
			return canon, role, mesh.TransportPeerMail, false, "associate_overnight_flag_required"
		}
		if !open {
			return canon, role, mesh.TransportPeerMail, false, "associate_daytime_fenced"
		}
		return canon, role, "non_ssh:peer-mail", true, ""
	case mesh.RoleAssociateObserveOnly:
		if !includeOvernight {
			return canon, role, mesh.TransportOffline, false, "associate_overnight_flag_required"
		}
		if !open {
			return canon, role, mesh.TransportOffline, false, "associate_daytime_fenced"
		}
		return canon, role, "non_ssh:offline-manifest", true, ""
	case mesh.RoleExcluded:
		return canon, role, "", false, "excluded_host"
	default:
		return canon, role, "", false, "unknown_host"
	}
}

func dispatchableSession(c AgentCandidate) bool {
	id := strings.TrimSpace(c.SessionID)
	if id == "" || id != c.SessionID || strings.ContainsAny(id, "/:\\ \t\r\n") || id == c.ProcessID {
		return false
	}
	return !syntheticReceiptID(id)
}

func syntheticReceiptID(id string) bool {
	for _, prefix := range []string{"mesh-", "offline-", "agywake-", "err-"} {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

func isChildOrEphemeralSession(a AgentCandidate) bool {
	tool := strings.ToLower(strings.TrimSpace(a.Tool))
	switch tool {
	case "claude", "codex", "agy", "cline":
	default:
		return true
	}
	combined := strings.ToLower(strings.TrimSpace(a.Name + " " + a.SessionID + " " + a.Status))
	if strings.Contains(combined, "bg-spare") {
		return true
	}
	if strings.Contains(combined, "print-worker") || strings.HasSuffix(strings.ToLower(strings.TrimSpace(a.Name)), "-p") {
		return true
	}
	if strings.Contains(combined, "subagent") || strings.Contains(combined, "child-") {
		return true
	}
	if strings.Contains(strings.ToLower(strings.TrimSpace(a.Status)), "stopped") {
		return true
	}
	return false
}

func NormalizeScopes(scopes []string) []string {
	if len(scopes) == 0 {
		return append([]string(nil), defaultScopes...)
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range scopes {
		for _, part := range strings.Split(s, ",") {
			p := strings.ToLower(strings.TrimSpace(part))
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return append([]string(nil), defaultScopes...)
	}
	return out
}

func classifyAndScoreScope(a AgentCandidate, scopes []string) (string, int) {
	haystack := strings.ToLower(a.Name + " " + a.Cwd + " " + a.ThreadID + " " + a.Tool)
	bestScope := scopes[0]
	bestScore := 0
	for _, sc := range scopes {
		score := 0
		if strings.Contains(haystack, sc) {
			score += 30
		}
		for _, kw := range scopeKeywordsFor(sc) {
			if strings.Contains(haystack, kw) {
				score += 20
			}
		}
		if score > bestScore {
			bestScore = score
			bestScope = sc
		}
	}
	if bestScore == 0 {
		if len(scopes) > 0 {
			bestScope = scopes[0]
		}
		bestScore = 10
	}
	if a.MailboxEnabled {
		bestScore += 25
	}
	switch strings.ToLower(strings.TrimSpace(a.Inbound)) {
	case "accept":
		bestScore += 20
	case "hold":
		bestScore += 5
	case "refuse":
		bestScore -= 30
	}
	return bestScope, bestScore
}

func (s *Service) MatchPeers(candidates []AgentCandidate, scopes []string, includeOvernight bool) MatchPeersResult {
	now := s.now()
	open, window := IsAssociateOvernightOpen(now)
	normScopes := NormalizeScopes(scopes)

	res := MatchPeersResult{
		WindowPT:       window,
		OvernightOpen:  open,
		Peers:          []MatchedPeer{},
		RefusedHazard5: []RefusedPeer{},
	}

	type dedupKey struct {
		host string
		pid  string
	}
	bestByHostPID := map[dedupKey]MatchedPeer{}
	var fallbackKeys []MatchedPeer

	for _, c := range candidates {
		if IsBannedCID(c.SessionID) || IsBannedCID(c.ThreadID) {
			res.RefusedHazard5 = append(res.RefusedHazard5, RefusedPeer{
				Host:      strings.TrimSpace(c.Host),
				SessionID: c.SessionID,
				CID8:      CID8(c.SessionID),
				Reason:    "REFUSED_HAZARD5_BANNED_CID",
			})
			continue
		}
		if isChildOrEphemeralSession(c) || !dispatchableSession(c) {
			continue
		}
		canon, role, transport, hostOK, hostReason := hostEligibleForCollab(c.Host, includeOvernight, now)
		if !hostOK {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(c.Inbound), "refuse") {
			continue
		}
		sc, score := classifyAndScoreScope(c, normScopes)
		addr := c.Address
		if addr == "" && canon != "" && c.SessionID != "" {
			addr = canon + "/" + c.SessionID
		}
		mp := MatchedPeer{
			Host:           canon,
			PID:            strings.TrimSpace(c.ProcessID),
			SessionID:      c.SessionID,
			CID8:           CID8(c.SessionID),
			Tool:           strings.ToLower(strings.TrimSpace(c.Tool)),
			Name:           c.Name,
			Role:           role,
			Transport:      transport,
			ScopeCategory:  sc,
			Score:          score,
			Inbound:        c.Inbound,
			MailboxEnabled: c.MailboxEnabled,
			Eligible:       hostOK,
			RefusalReason:  hostReason,
			Address:        addr,
		}
		mp.WorkloadReadiness = WorkloadReadinessUnknown
		if s.RequireKnownWorkloadReadiness {
			mp.Eligible = false
			mp.RefusalReason = "recipient_workload_readiness_unknown"
		}
		if mp.PID == "" {
			fallbackKeys = append(fallbackKeys, mp)
			continue
		}
		k := dedupKey{host: canon, pid: mp.PID}
		prev, exists := bestByHostPID[k]
		if !exists || mp.Score > prev.Score || (mp.Score == prev.Score && mp.SessionID < prev.SessionID) {
			bestByHostPID[k] = mp
		}
	}

	seenSession := map[string]bool{}
	for _, mp := range bestByHostPID {
		seenSession[mp.Host+"/"+mp.SessionID] = true
		res.Peers = append(res.Peers, mp)
	}
	for _, mp := range fallbackKeys {
		key := mp.Host + "/" + mp.SessionID
		if seenSession[key] {
			continue
		}
		seenSession[key] = true
		res.Peers = append(res.Peers, mp)
	}

	sort.Slice(res.Peers, func(i, j int) bool {
		if res.Peers[i].Score != res.Peers[j].Score {
			return res.Peers[i].Score > res.Peers[j].Score
		}
		if res.Peers[i].Host != res.Peers[j].Host {
			return res.Peers[i].Host < res.Peers[j].Host
		}
		return res.Peers[i].SessionID < res.Peers[j].SessionID
	})
	return res
}

func ScrubMessage(raw string) string {
	out := strings.ReplaceAll(raw, "\r\n", "\n")
	for _, re := range secretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED]")
	}
	trimmed := strings.TrimSpace(out)
	if !strings.HasPrefix(trimmed, "[NO-ACK-LOOP]") {
		trimmed = "[NO-ACK-LOOP] " + trimmed
	}
	return trimmed
}

func DefaultTier1ConflictCheck(ctx context.Context, repo string, paths []string) (bool, string, error) {
	if strings.TrimSpace(repo) == "" || len(paths) == 0 {
		return false, "repo_and_paths_required", errors.New("repo and paths required")
	}
	args := []string{"conflict-check", "--repo", repo, "--json", "--paths"}
	for _, path := range paths {
		if strings.TrimSpace(path) == "" || strings.HasPrefix(path, "-") {
			return false, "invalid_path", errors.New("empty path or option in path list")
		}
		args = append(args, path)
	}
	out, err := exec.CommandContext(ctx, "hg-tier1", args...).Output()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || strings.TrimSpace(string(out)) == "" {
			return false, "tier1_failed", err
		}
	}
	var result struct {
		Paths     []string          `json:"paths"`
		Conflicts []json.RawMessage `json:"conflicts"`
	}
	if json.Unmarshal(out, &result) != nil || result.Conflicts == nil {
		return false, "tier1_invalid_response", errors.New("invalid tier1 conflict response")
	}
	expected := slices.Clone(paths)
	slices.Sort(expected)
	slices.Sort(result.Paths)
	if !slices.Equal(expected, result.Paths) {
		return false, "tier1_path_mismatch", errors.New("tier1 returned different paths")
	}
	if len(result.Conflicts) != 0 {
		return false, "CONFLICT", nil
	}
	if err != nil {
		return false, "tier1_failed", err
	}
	return true, "CLEAR", nil
}

func DefaultAGYWake(ctx context.Context, host, cid, body string) (string, error) {
	cmd := exec.CommandContext(ctx, "agy-http-wake", "--fallback-peer-mesh", "--host", host, "--cid", cid, "--message", ScrubMessage(body))
	cmd.Stdin = nil
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := strings.TrimSpace(buf.String())
	if err != nil {
		if out != "" {
			return out, fmt.Errorf("agy-http-wake: %w (%s)", err, out)
		}
		return "", err
	}
	return out, nil
}

func DefaultGCloudSpotHosts(ctx context.Context) ([]HostCapacity, error) {
	cmd := exec.CommandContext(ctx, "gcloud", "compute", "instances", "list", "--filter=status=RUNNING", "--format=json(name,zone)")
	cmd.Stdin = nil
	var buf bytes.Buffer
	cmd.Stdout = &buf
	err := cmd.Run()
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Name string `json:"name"`
		Zone string `json:"zone"`
	}
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
		return nil, err
	}
	var out []HostCapacity
	for _, r := range rows {
		if strings.HasPrefix(r.Name, "cloud-") || strings.HasPrefix(r.Name, "spot-") {
			out = append(out, HostCapacity{
				Host:      r.Name,
				Role:      "gcp_spot",
				Transport: "ssh_spot",
				Eligible:  true,
			})
		}
	}
	return out, nil
}

func (s *Service) ProposeLanes(ctx context.Context, lanes []LaneSpec, includeOvernight bool) (ProposeLanesResult, error) {
	now := s.now()
	checker := s.ConflictCheck
	if checker == nil {
		checker = DefaultTier1ConflictCheck
	}
	res := ProposeLanesResult{
		Tier1Checked: true,
		Lanes:        make([]ProposedLane, 0, len(lanes)),
	}
	for i, l := range lanes {
		id := strings.TrimSpace(l.ID)
		if id == "" {
			id = fmt.Sprintf("lane-%d", i+1)
		}
		sc := strings.ToLower(strings.TrimSpace(l.ScopeCategory))
		if sc == "" {
			sc = "scope-a"
		}
		pl := ProposedLane{
			ID:            id,
			Repo:          strings.TrimSpace(l.Repo),
			Paths:         append([]string(nil), l.Paths...),
			ScopeCategory: sc,
			TargetHost:    strings.TrimSpace(l.TargetHost),
			TargetSession: strings.TrimSpace(l.TargetSession),
			AutoSend:      true,
		}
		if IsBannedCID(pl.TargetSession) {
			pl.Tier1Verdict = "REFUSED"
			pl.Eligible = false
			pl.RefusalReason = "REFUSED_HAZARD5_BANNED_CID"
			res.RefusedCount++
			res.Lanes = append(res.Lanes, pl)
			continue
		}
		if pl.TargetHost != "" {
			canon, role, transport, ok, reason := hostEligibleForCollab(pl.TargetHost, includeOvernight, now)
			pl.TargetHost = canon
			pl.Transport = transport
			if role == mesh.RoleAssociateConsented || role == mesh.RoleAssociateObserveOnly {
				pl.AutoSend = false
			}
			if !ok {
				pl.Tier1Verdict = "REFUSED"
				pl.Eligible = false
				pl.RefusalReason = reason
				res.RefusedCount++
				res.Lanes = append(res.Lanes, pl)
				continue
			}
		}
		if pl.Repo == "" || len(pl.Paths) == 0 {
			pl.Tier1Verdict = "REFUSED"
			pl.Eligible = false
			pl.RefusalReason = "repo_and_paths_required"
			res.RefusedCount++
			res.Lanes = append(res.Lanes, pl)
			continue
		}
		clear, detail, err := checker(ctx, pl.Repo, pl.Paths)
		if err != nil || !clear {
			pl.Tier1Verdict = "CONFLICT"
			if detail != "" {
				pl.Tier1Detail = detail
			} else if err != nil {
				pl.Tier1Detail = err.Error()
			}
			pl.Eligible = false
			pl.RefusalReason = "tier1_conflict_refused"
			res.RefusedCount++
			res.Lanes = append(res.Lanes, pl)
			continue
		}
		pl.Tier1Verdict = "CLEAR"
		pl.Tier1Detail = detail
		pl.Eligible = true
		body := l.Summary
		if body == "" {
			body = fmt.Sprintf("Supplemental lane %s in %s (%s). Claim via hg-tier1 --channel-only before editing.", pl.ID, pl.Repo, strings.Join(pl.Paths, ","))
		}
		if l.TestCmd != "" {
			body += " Verify: " + l.TestCmd
		}
		pl.Body = ScrubMessage(body)
		res.ClearCount++
		res.Lanes = append(res.Lanes, pl)
	}
	return res, nil
}

func (s *Service) RankHosts(ctx context.Context, requestedHosts []string, includeOvernight bool) []HostCapacity {
	now := s.now()
	samples := s.readPSI(now)
	allocByHost := s.readAlloc()

	hosts := requestedHosts
	discover := len(hosts) == 0
	if discover {
		hosts = []string{"node-4", "node-1", "node-5", "node-3", "node-2", "node-6", "node-10", "owner-wsl-2", "owner-wsl-1", "owner-wsl-3", "cloud-1"}
	}
	var runningSpots map[string]bool
	for _, host := range hosts {
		if _, role := CanonicalHostAndRole(host); role != "gcp_spot" || s.ListSpotHosts == nil {
			continue
		}
		spots, err := s.ListSpotHosts(ctx)
		if err == nil {
			runningSpots = make(map[string]bool, len(spots))
			for _, spot := range spots {
				name, role := CanonicalHostAndRole(spot.Host)
				if role == "gcp_spot" && spot.Eligible {
					runningSpots[name] = true
					if discover {
						hosts = append(hosts, name)
					}
				}
			}
		}
		break
	}

	seen := map[string]bool{}
	var out []HostCapacity
	for _, raw := range hosts {
		canon, _, transport, ok, reason := hostEligibleForCollab(raw, includeOvernight, now)
		if canon == "" || seen[canon] {
			continue
		}
		seen[canon] = true
		canonHost, role := CanonicalHostAndRole(canon)
		hc := HostCapacity{
			Host:          canonHost,
			Role:          role,
			Transport:     transport,
			Eligible:      ok,
			RefusalReason: reason,
			Score:         50,
		}
		if p, exists := samples[canonHost]; exists && p.Refusal == "" {
			hc.CPUSome, hc.MemSome, hc.IOSome = p.CPU, p.Memory, p.IO
			hc.MemAvailGiB = p.AvailableGiB
			if p.hasPercent {
				hc.MemAvailPct = &p.AvailablePercent
			}
		}
		hc.AllocMode = allocByHost[canonHost]
		if hc.Eligible {
			if strings.EqualFold(hc.AllocMode, "PARK") {
				hc.RefusalReason = "alloc_parked"
			} else {
				hc.RefusalReason = observedCapacityRefusal(canonHost, samples, runningSpots)
			}
			hc.Eligible = hc.RefusalReason == ""
		}
		if hc.Eligible {
			score := 70 - int(hc.CPUSome/2) - int(hc.MemSome) - int(hc.IOSome/2)
			if role == "gcp_spot" {
				score += 20
			}
			if canonHost == "node-4" || canonHost == "node-1" || canonHost == "node-5" {
				score += 10
			}
			if hc.MemAvailGiB > 0 {
				score += int(hc.MemAvailGiB / 8)
			}
			hc.Score = score
		} else {
			hc.Score = -1
		}
		out = append(out, hc)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Eligible != out[j].Eligible {
			return out[i].Eligible
		}
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Host < out[j].Host
	})
	return out
}

func (s *Service) readPSI(now time.Time) map[string]kernelCapacity {
	f, err := os.Open(s.PSIPath)
	if err != nil {
		psiMissOnce.Do(func() {
			slog.Warn("capacity_state_unreadable", "file", "psi", "error", err.Error(), "effect", "no observed capacity for any host")
		})
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	var header struct {
		Schema string `json:"schema"`
	}
	if json.Unmarshal(data, &header) != nil {
		return nil
	}
	if header.Schema != "" {
		rows, _ := decodeKernelCapacity(data, now)
		return rows
	}
	info, err := f.Stat()
	if err != nil || now.Before(info.ModTime()) || now.Sub(info.ModTime()) > 30*time.Second {
		return nil
	}
	return decodeLegacyKernelCapacity(data)
}

func (s *Service) readAlloc() map[string]string {
	out := map[string]string{}
	if s == nil || s.AllocPath == "" {
		return out
	}
	b, err := os.ReadFile(s.AllocPath)
	if err != nil {
		allocMissOnce.Do(func() {
			slog.Warn("capacity_state_unreadable", "file", "alloc", "error", err.Error(), "effect", "no allocation mode shown for any host")
		})
		return out
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return out
	}
	if hostsRaw, ok := doc["hosts"].(map[string]any); ok {
		for k, v := range hostsRaw {
			canon, _ := CanonicalHostAndRole(k)
			if m, ok := v.(map[string]any); ok {
				if mode, ok := m["mode"].(string); ok {
					out[canon] = mode
				}
			} else if mode, ok := v.(string); ok {
				out[canon] = mode
			}
		}
	}
	return out
}

func (s *Service) SelfOrganize(ctx context.Context, candidates []AgentCandidate, lanes []LaneSpec, scopes, hosts []string, includeOvernight, apply bool) (SelfOrganizeResult, error) {
	now := s.now()
	matched := s.MatchPeers(candidates, scopes, includeOvernight)
	rankedHosts := s.RankHosts(ctx, hosts, includeOvernight)

	ranks := map[string]HostCapacity{}
	for _, hc := range rankedHosts {
		ranks[hc.Host] = hc
	}
	hostFilter := map[string]bool{}
	for _, h := range hosts {
		canon, _ := CanonicalHostAndRole(h)
		if canon != "" {
			hostFilter[canon] = true
		}
	}

	readinessDeferred := 0
	type assignment struct {
		peer   MatchedPeer
		laneID string
		body   string
	}
	var assignments []assignment
	byTarget := make(map[string][]MatchedPeer)
	var targetOrder []string
	for _, p := range matched.Peers {
		if len(hostFilter) > 0 && !hostFilter[p.Host] {
			continue
		}
		if p.RefusalReason == "recipient_workload_readiness_unknown" {
			readinessDeferred++
			continue
		}
		if !eligibleRankedPeer(p, ranks) {
			continue
		}
		if p.Role == mesh.RoleAssociateConsented || p.Role == mesh.RoleAssociateObserveOnly {
			continue
		}
		if strings.EqualFold(p.Inbound, "hold") || (!p.MailboxEnabled && !strings.EqualFold(p.Inbound, "accept")) {
			continue
		}
		dec := mesh.EvaluatePolicy(mesh.RouteRequest{ToHost: p.Host, Action: mesh.ActionSend, AutoSend: p.Role == mesh.RoleStudio})
		if !dec.Allowed {
			continue
		}
		p.Address = p.Host + "/" + p.SessionID
		if len(byTarget[p.Address]) == 0 {
			targetOrder = append(targetOrder, p.Address)
		}
		byTarget[p.Address] = append(byTarget[p.Address], p)
	}

	res := SelfOrganizeResult{
		ReadinessDeferred: readinessDeferred,
		Apply:             apply,
		WindowPT:          matched.WindowPT,
		OvernightOpen:     matched.OvernightOpen,
		Hosts:             rankedHosts,
		RefusedHazard5:    matched.RefusedHazard5,
		Receipts:          []DeliveryReceipt{},
	}

	if len(lanes) == 0 {
		for _, target := range targetOrder {
			peers := byTarget[target]
			if len(peers) == 1 {
				p := peers[0]
				body := fmt.Sprintf("Self-organize %s lane dispatch for %s (%s): inspect uncommitted/open %s slices via hg-tier1 --channel-only before editing.", p.ScopeCategory, p.Host, p.CID8, p.ScopeCategory)
				assignments = append(assignments, assignment{peer: p, body: body})
			}
		}
	} else {
		pr, err := s.ProposeLanes(ctx, lanes, includeOvernight)
		if err != nil {
			return res, err
		}
		res.Lanes = pr.Lanes
		for i := range res.Lanes {
			l := &res.Lanes[i]
			if !l.Eligible {
				continue
			}
			peers := byTarget[l.TargetHost+"/"+l.TargetSession]
			if !l.AutoSend || len(peers) != 1 {
				l.Eligible, l.AutoSend = false, false
				l.RefusalReason = "exact_dispatch_target_unavailable"
				continue
			}
			assignments = append(assignments, assignment{peer: peers[0], laneID: l.ID, body: l.Body})
		}
	}

	recruitedMap := make(map[string]bool)
	for _, a := range assignments {
		p := a.peer
		if !recruitedMap[p.Address] {
			res.RecruitedPeers = append(res.RecruitedPeers, p)
			recruitedMap[p.Address] = true
		}
		if !apply {
			continue
		}
		rec := DeliveryReceipt{
			LaneID:    a.laneID,
			Target:    p.Address,
			Host:      p.Host,
			Transport: p.Transport,
			UpdatedAt: now.UTC().Format(time.RFC3339),
		}
		if s.Send != nil {
			id, delivered, err := s.Send(ctx, p.Address, ScrubMessage(a.body))
			switch {
			case err != nil:
				rec.Error = err.Error()
			case strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id || syntheticReceiptID(id):
				rec.Error = "missing_or_synthetic_transport_receipt"
			default:
				rec.MsgID, rec.Queued, rec.Delivered = id, true, delivered
			}
		} else {
			rec.Error = "receipt_capable_transport_unavailable"
		}
		rec.WeakestState = WeakestReceiptState(rec)
		res.Receipts = append(res.Receipts, rec)
	}
	return res, s.SaveReceipts(res.Receipts)
}

func WeakestReceiptState(r DeliveryReceipt) string {
	if strings.TrimSpace(r.MsgID) == "" || syntheticReceiptID(r.MsgID) {
		return "failed"
	}
	if r.ClaimedOrVerified {
		return "claimed_or_verified"
	}
	if r.Read {
		return "read"
	}
	if r.Delivered {
		return "delivered"
	}
	if r.Queued {
		return "queued"
	}
	return "failed"
}

func stateRank(state string) int {
	switch state {
	case "claimed_or_verified":
		return 4
	case "read":
		return 3
	case "delivered":
		return 2
	case "queued":
		return 1
	default:
		return 0
	}
}

func (s *Service) receiptFilePath() string {
	dir := ""
	if s != nil && s.StateDir != "" {
		dir = s.StateDir
	} else {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "state", "fleet-mesh")
	}
	return filepath.Join(dir, "collab-receipts.json")
}

func (s *Service) SaveReceipts(incoming []DeliveryReceipt) error {
	if len(incoming) == 0 {
		return nil
	}
	p := s.receiptFilePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	existing, _ := s.loadReceiptsMap()
	for _, r := range incoming {
		if strings.TrimSpace(r.MsgID) == "" || syntheticReceiptID(r.MsgID) {
			continue
		}
		r.WeakestState = WeakestReceiptState(r)
		existing[r.MsgID] = r
	}
	b, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", p, os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (s *Service) loadReceiptsMap() (map[string]DeliveryReceipt, error) {
	out := map[string]DeliveryReceipt{}
	p := s.receiptFilePath()
	b, err := os.ReadFile(p)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return map[string]DeliveryReceipt{}, err
	}
	for id, rec := range out {
		if syntheticReceiptID(id) || strings.TrimSpace(rec.MsgID) == "" || id != rec.MsgID {
			out[id] = DeliveryReceipt{Target: rec.Target, Host: rec.Host, LaneID: rec.LaneID, Transport: rec.Transport, UpdatedAt: rec.UpdatedAt, WeakestState: "failed", Error: "unverified_stored_receipt"}
		}
	}
	return out, nil
}

func (s *Service) VerifyReceipts(msgIDs []string) (VerifyReceiptsResult, error) {
	store, err := s.readVerificationLedger()
	if err != nil {
		return VerifyReceiptsResult{}, err
	}
	var list []DeliveryReceipt
	if len(msgIDs) == 0 {
		for id := range store {
			list = append(list, lookupReceipt(store, id))
		}
	} else {
		for _, id := range msgIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			list = append(list, lookupReceipt(store, id))
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].MsgID < list[j].MsgID
	})
	weakest := "claimed_or_verified"
	if len(list) == 0 {
		weakest = "none"
	} else {
		for _, r := range list {
			if r.WeakestState == "failed" {
				weakest = "failed"
				break
			}
			if stateRank(r.WeakestState) < stateRank(weakest) {
				weakest = r.WeakestState
			}
		}
	}
	return VerifyReceiptsResult{
		WeakestState: weakest,
		Count:        len(list),
		Receipts:     list,
	}, nil
}
