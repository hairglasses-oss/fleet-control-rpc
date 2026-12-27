package api

import (
	"net/http"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh"
)

var DefaultTeammateNodes = []string{}

var defaultAssociateNodeHids = map[string]string{}

type TeammatePolicy struct {
	byHid      map[string]bool
	associates map[string]bool
	denied     map[string]bool
	names      map[string]string
}

func teammateCandidateKeys(h model.RegistryHost) []string {
	raw := append([]string{h.Hid, h.RegistryName, h.SSHAlias}, h.Aliases...)
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, nm := range raw {
		k := strings.ToLower(strings.TrimSpace(nm))
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func TeammatesFromRegistry(hosts []model.RegistryHost) TeammatePolicy {
	p := TeammatePolicy{
		byHid:      map[string]bool{},
		associates: map[string]bool{},
		denied:     map[string]bool{},
		names:      map[string]string{},
	}
	for _, h := range hosts {
		allKeys := teammateCandidateKeys(h)
		person := strings.ToLower(strings.TrimSpace(h.Person))
		tier := strings.ToLower(strings.TrimSpace(h.Tier))
		isAssociate := person == "associate" || tier == "associate"
		hasRestrictedOrg := false
		for _, c := range h.ContentClasses {
			if strings.EqualFold(strings.TrimSpace(c), "restricted-org") {
				hasRestrictedOrg = true
				break
			}
		}
		staticDenied := false
		for _, nm := range allKeys {
			if _, blocked := exclude.Static(model.Host{SSHAlias: nm}); blocked {
				staticDenied = true
				break
			}
		}
		if (person != "teammate" && !isAssociate) ||
			strings.ToLower(strings.TrimSpace(h.OwnerClass)) != "third-party-shared" ||
			strings.ToLower(strings.TrimSpace(h.Scope)) != "studio" ||
			hasRestrictedOrg ||
			staticDenied {
			for _, k := range allKeys {
				p.denied[k] = true
			}
			continue
		}
		hasPeerMail := false
		for _, tr := range h.Transports {
			if strings.EqualFold(strings.TrimSpace(tr), "peer-mail") {
				hasPeerMail = true
				break
			}
		}
		if isAssociate {
			p.associates[h.Hid] = true
			for _, k := range allKeys {
				p.names[k] = h.Hid
			}
		}
		if !hasPeerMail {
			continue
		}
		p.byHid[h.Hid] = true
		for _, k := range allKeys {
			p.names[k] = h.Hid
		}
	}
	for _, nm := range DefaultTeammateNodes {
		k := strings.ToLower(strings.TrimSpace(nm))
		if k == "" || p.denied[k] {
			continue
		}
		if _, blocked := exclude.Static(model.Host{SSHAlias: k}); blocked {
			continue
		}
		if _, exists := p.names[k]; !exists {
			if hid, ok := defaultAssociateNodeHids[k]; ok {
				p.names[k] = hid
			} else {
				p.names[k] = k
			}
		}
	}
	return p
}

func (p TeammatePolicy) PeerMailAllowed(hid string) bool {
	return p.byHid[hid]
}

func (p TeammatePolicy) IsAssociate(hid string) bool {
	return p.associates[hid]
}

func (p TeammatePolicy) Tier(hid string) string {
	if p.associates[hid] {
		return "associate"
	}
	return ""
}

func (p TeammatePolicy) NoHeartbeatExpected(hid string) bool {
	return p.associates[hid]
}

func (p TeammatePolicy) MatchNode(n Node) (string, bool) {
	key := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n.Name)), ".")
	if key == "" {
		return "", false
	}
	shortKey := strings.TrimSuffix(strings.TrimSuffix(key, ".example.invalid"), ".example-tailnet.ts."+"net")
	for _, cand := range []string{key, shortKey} {
		if cand == "" {
			continue
		}
		if _, blocked := exclude.Static(model.Host{SSHAlias: cand}); blocked {
			return "", false
		}
		if p.denied[cand] {
			return "", false
		}
	}
	for _, cand := range []string{key, shortKey} {
		if cand != "" {
			if hid, ok := p.names[cand]; ok {
				return hid, true
			}
		}
	}
	for _, cand := range []string{key, shortKey} {
		if cand != "" {
			if hid, ok := defaultAssociateNodeHids[cand]; ok {
				return hid, true
			}
		}
	}
	if n.HasTag("tag:" + model.TagWSL) {
		if mesh.IsStudioHost(shortKey) {
			return "", false
		}
		return shortKey, true
	}
	return "", false
}

func teammateRouteAllowed(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/v1/healthz", "/v1/hosts", "/v1/advise", "/v1/sessions", "/v1/resolve", "/v1/services":
		return true
	default:
		return false
	}
}
