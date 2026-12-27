package mesh

import (
	"errors"
	"fmt"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/hostfence"
)

const (
	PolicySchema             = "fleet.mesh.policy.v1"
	RoleStudio               = "studio"
	RoleAssociateConsented   = "consented_associate"
	RoleAssociateObserveOnly = "observe_only"
	RoleExcluded             = "excluded"
	RoleUnknown              = "unknown"

	VerdictPermit = "PERMIT"
	VerdictForbid = "FORBID"

	ActionSend     = "send"
	ActionPeerMail = "peer-mail"
	ActionFanout   = "fanout"
	ActionSpawn    = "spawn"
	ActionSSH      = "ssh"
	ActionObserve  = "observe"
	ActionStatus   = "status"

	TransportPeerMail = "peer-mail"
	TransportSSH      = "ssh"
	TransportOffline  = "offline-manifest"
)

type RouteRequest struct {
	FromHost  string `json:"from_host,omitempty"`
	ToHost    string `json:"to_host"`
	Action    string `json:"action"`
	Transport string `json:"transport,omitempty"`
	AutoSend  bool   `json:"auto_send"`
}

type PolicyDecision struct {
	Schema            string `json:"schema"`
	Allowed           bool   `json:"allowed"`
	Verdict           string `json:"verdict"`
	FromHost          string `json:"from_host,omitempty"`
	TargetHost        string `json:"target_host"`
	CanonicalHost     string `json:"canonical_host"`
	Role              string `json:"role"`
	Action            string `json:"action"`
	Transport         string `json:"transport"`
	AutoSend          bool   `json:"auto_send"`
	EffectiveAutoSend bool   `json:"effective_auto_send"`
	PeerMailAllowed   bool   `json:"peer_mail_allowed"`
	LiveSSHAllowed    bool   `json:"live_ssh_allowed"`
	FanoutAllowed     bool   `json:"fanout_allowed"`
	ReasonCode        string `json:"reason_code"`
	Reason            string `json:"reason"`
}

var studioHostAliases = map[string]string{
	"node-1":            "node-1",
	"studio-host":       "node-1",
	"studio-host-1":     "node-1",
	"node-2":            "node-2",
	"studio-host-2":     "node-2",
	"node-3":            "node-3",
	"studio-host-3":     "node-3",
	"node-4":            "node-4",
	"studio-host-4":     "node-4",
	"node-5":            "node-5",
	"studio-host-5":     "node-5",
	"workstation-alpha": "node-5",
	"node-6":            "node-6",
	"studio-host-6":     "node-6",
	"workstation-beta":  "node-6",
	"node-10":           "node-10",
	"studio-host-10":    "node-10",
	"owner-dev-2":       "owner-wsl-2",
	"owner-host-2":      "owner-wsl-2",
	"owner-wsl-2":       "owner-wsl-2",
	"owner-dev-1":       "owner-wsl-1",
	"owner-wsl-1":       "owner-wsl-1",
	"owner-dev-3":       "owner-wsl-3",
	"owner-wsl-3":       "owner-wsl-3",
	"owner-host-3":      "owner-wsl-3",
}

var associateHostAliases = map[string]struct {
	canon string
	role  string
}{
	"assoc-consented":        {canon: "assoc-consented-wsl", role: RoleAssociateConsented},
	"assoc-consented-wsl":    {canon: "assoc-consented-wsl", role: RoleAssociateConsented},
	"consented-associate":    {canon: "assoc-consented-wsl", role: RoleAssociateConsented},
	"assoc-observe":          {canon: "assoc-observe-wsl", role: RoleAssociateObserveOnly},
	"assoc-observe-wsl":      {canon: "assoc-observe-wsl", role: RoleAssociateObserveOnly},
	"observe-only-associate": {canon: "assoc-observe-wsl", role: RoleAssociateObserveOnly},
}

func stripHostTarget(raw string) string {
	s := strings.TrimSpace(raw)
	if hostPart, _, ok := strings.Cut(s, "/"); ok {
		s = hostPart
	}
	if label, _, ok := strings.Cut(s, "."); ok && (strings.HasSuffix(strings.ToLower(s), ".example.invalid") || strings.HasSuffix(strings.ToLower(s), ".ts."+"net")) {
		s = label
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func ClassifyHost(raw string) (canonical, role string) {
	h := stripHostTarget(raw)
	if h == "" {
		return "", RoleUnknown
	}
	prefixes, cfgErr := hostfence.Prefixes()
	if cfgErr != nil {
		// Fail closed: the exclusion configuration is unusable, so every host is excluded.
		return h, RoleExcluded
	}
	if canon, ok := studioHostAliases[h]; ok {
		return canon, RoleStudio
	}
	if assoc, ok := associateHostAliases[h]; ok {
		return assoc.canon, assoc.role
	}
	if strings.HasPrefix(h, "assoc-consented-") || strings.HasPrefix(h, "consented-associate-") {
		return h, RoleAssociateConsented
	}
	if strings.HasPrefix(h, "assoc-observe-") || strings.HasPrefix(h, "observe-only-associate-") {
		return h, RoleAssociateObserveOnly
	}
	if strings.Contains(h, "restricted-org") {
		return h, RoleExcluded
	}
	for _, p := range prefixes {
		if h == p || strings.HasPrefix(h, p+"-") {
			return h, RoleExcluded
		}
	}
	return h, RoleUnknown
}

func IsStudioHost(raw string) bool {
	_, role := ClassifyHost(raw)
	return role == RoleStudio
}

func IsAssociateHost(raw string) bool {
	_, role := ClassifyHost(raw)
	return role == RoleAssociateConsented || role == RoleAssociateObserveOnly
}

func normalizeAction(raw string) string {
	a := strings.ToLower(strings.TrimSpace(raw))
	if a == "" {
		return ActionSend
	}
	return a
}

func normalizeTransport(raw, action, role string) string {
	t := strings.ToLower(strings.TrimSpace(raw))
	if t != "" {
		return t
	}
	if action == ActionSSH || action == ActionSpawn {
		return TransportSSH
	}
	if role == RoleAssociateObserveOnly {
		return TransportOffline
	}
	return TransportPeerMail
}

func EvaluatePolicy(req RouteRequest) PolicyDecision {
	action := normalizeAction(req.Action)
	canon, role := ClassifyHost(req.ToHost)
	transport := normalizeTransport(req.Transport, action, role)

	dec := PolicyDecision{
		Schema:        PolicySchema,
		Verdict:       VerdictForbid,
		FromHost:      strings.TrimSpace(req.FromHost),
		TargetHost:    strings.TrimSpace(req.ToHost),
		CanonicalHost: canon,
		Role:          role,
		Action:        action,
		Transport:     transport,
		AutoSend:      req.AutoSend,
	}

	if strings.TrimSpace(req.ToHost) == "" {
		dec.ReasonCode = "empty_target_host"
		dec.Reason = "target host is empty"
		return dec
	}

	if req.FromHost != "" {
		fromCanon, fromRole := ClassifyHost(req.FromHost)
		if fromRole == RoleAssociateObserveOnly && (action == ActionSend || action == ActionPeerMail || action == ActionFanout || action == ActionSpawn || action == ActionSSH) {
			dec.ReasonCode = "owner_dev_3_source_outbound_forbidden"
			dec.Reason = fmt.Sprintf("%s is observe-only and cannot originate outbound mesh messages or ssh", fromCanon)
			return dec
		}
		if fromRole == RoleExcluded {
			dec.ReasonCode = "excluded_source_host"
			dec.Reason = fmt.Sprintf("source host %q is excluded by placement-exclusion policy", req.FromHost)
			return dec
		}
	}

	switch role {
	case RoleStudio:
		dec.PeerMailAllowed = true
		dec.LiveSSHAllowed = true
		dec.FanoutAllowed = true
		switch action {
		case ActionSend, ActionPeerMail, ActionFanout, ActionSpawn, ActionSSH, ActionObserve, ActionStatus:
			dec.Allowed = true
			dec.Verdict = VerdictPermit
			dec.EffectiveAutoSend = req.AutoSend
			dec.ReasonCode = "studio_host_permitted"
			dec.Reason = fmt.Sprintf("studio host %s permits %s", canon, action)
			return dec
		default:
			dec.ReasonCode = "unsupported_action"
			dec.Reason = fmt.Sprintf("unsupported mesh action %q", action)
			return dec
		}

	case RoleAssociateConsented:
		dec.PeerMailAllowed = true
		dec.LiveSSHAllowed = false
		dec.FanoutAllowed = false
		dec.EffectiveAutoSend = false
		if transport == TransportSSH || action == ActionSSH {
			dec.ReasonCode = "associate_live_ssh_forbidden"
			dec.Reason = fmt.Sprintf("%s is a consented associate host; live ssh is strictly forbidden", canon)
			return dec
		}
		if action == ActionFanout || action == ActionSpawn {
			dec.ReasonCode = "associate_fanout_forbidden"
			dec.Reason = fmt.Sprintf("%s is a consented associate host; automated fanout and spawn are forbidden", canon)
			return dec
		}
		if req.AutoSend {
			dec.ReasonCode = "associate_auto_send_forbidden"
			dec.Reason = fmt.Sprintf("%s requires auto_send=false (manual operator review required before sending)", canon)
			return dec
		}
		switch action {
		case ActionSend, ActionPeerMail, ActionObserve, ActionStatus:
			dec.Allowed = true
			dec.Verdict = VerdictPermit
			dec.Transport = TransportPeerMail
			dec.ReasonCode = "associate_peer_mail_permitted"
			dec.Reason = fmt.Sprintf("%s permits peer-mail and observe with auto_send=false and zero live ssh", canon)
			return dec
		default:
			dec.ReasonCode = "associate_action_forbidden"
			dec.Reason = fmt.Sprintf("%s forbids action %q", canon, action)
			return dec
		}

	case RoleAssociateObserveOnly:
		dec.PeerMailAllowed = false
		dec.LiveSSHAllowed = false
		dec.FanoutAllowed = false
		dec.EffectiveAutoSend = false
		if transport == TransportSSH || action == ActionSSH {
			dec.ReasonCode = "owner_dev_3_live_ssh_forbidden"
			dec.Reason = fmt.Sprintf("%s is observe-only; live ssh is strictly forbidden", canon)
			return dec
		}
		if req.AutoSend {
			dec.ReasonCode = "owner_dev_3_auto_send_forbidden"
			dec.Reason = fmt.Sprintf("%s is observe-only; auto_send is forbidden", canon)
			return dec
		}
		if action == ActionObserve || action == ActionStatus {
			dec.Allowed = true
			dec.Verdict = VerdictPermit
			dec.Transport = TransportOffline
			dec.ReasonCode = "owner_dev_3_observe_only_permitted"
			dec.Reason = fmt.Sprintf("%s permits offline observe/status only", canon)
			return dec
		}
		dec.ReasonCode = "owner_dev_3_observe_only_fence"
		dec.Reason = fmt.Sprintf("%s is observe-only; %s is forbidden (peer-mail, fanout, spawn, and live ssh are denied)", canon, action)
		return dec

	case RoleExcluded:
		dec.ReasonCode = "excluded_host"
		dec.Reason = fmt.Sprintf("target host %q is excluded by placement and mesh policy", canon)
		return dec

	default:
		dec.ReasonCode = "unknown_host_denied"
		dec.Reason = fmt.Sprintf("target host %q is not an enrolled studio or associate host (fail-closed)", canon)
		return dec
	}
}

func EnforceRoutePolicy(req RouteRequest) (RouteRequest, PolicyDecision, error) {
	normalized := req
	_, role := ClassifyHost(req.ToHost)
	if role == RoleAssociateConsented && (normalizeAction(req.Action) == ActionObserve || normalizeAction(req.Action) == ActionStatus) {
		normalized.AutoSend = false
	}
	dec := EvaluatePolicy(normalized)
	if !dec.Allowed {
		return normalized, dec, errors.New(dec.Reason)
	}
	normalized.CanonicalHostSafe(dec.CanonicalHost)
	normalized.AutoSend = dec.EffectiveAutoSend
	normalized.Transport = dec.Transport
	return normalized, dec, nil
}

func (r *RouteRequest) CanonicalHostSafe(canon string) {
	if canon == "" {
		return
	}
	if _, sess, ok := strings.Cut(r.ToHost, "/"); ok && sess != "" {
		r.ToHost = canon + "/" + sess
		return
	}
	r.ToHost = canon
}
