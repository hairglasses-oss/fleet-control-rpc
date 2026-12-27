// Package exclude is the controller's hard placement exclusion: the
// hosts the fleet controller must never place on or launch on, whatever a
// request asks for.
//
// The list lives here, in controller code, not in registry/hosts.yaml. The
// registry is owned by the host registry repository and is fixed as read-only and
// unchanged in v1, and a safety stop must not
// depend on another repository's edit or review: deleting a registry row or
// field must never make a host placeable. So the named hosts are compiled in,
// and the registry is only read, never trusted to allow:
//
//   - compiled-in names: home-pc, laptop-2, laptop-1, matched against
//     a host's hid, registry_name, ssh alias and registry aliases. These are
//     example names for a public checkout. A deployment replaces them by
//     editing the denied map below; there is no flag or file for this list;
//   - any name containing "restricted-org", "restricted-tenant" or
//     "restrictedorg" (a host that belongs to a restricted organisation);
//   - from the registry, read-only: owner_class other than personal
//     (employer-managed, third-party-shared, missing), scope work, or "restricted-org"
//     in receive-content-classes;
//   - once a registry is loaded, a host with no registry row (owner unknown).
//
// Every rule only adds exclusions. There is no allow list, flag or request
// field that removes one.
package exclude

import (
	"sort"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// denied is the compiled-in placement-exclusion list: name -> why. Names are lower case.
//
// The three names are examples for a public checkout; tests across the
// controller, mesh and place packages use them as the excluded hosts.
//
// An earlier entry for the alias workstation-beta was removed: the alias now
// names a fleet-standard host (studio-host-6), and the entry had hard-excluded
// it through its registry alias. Placement on studio-host-6 still needs its
// fleet-host-verify PASS receipt, like every host (internal/controller/place/receipt.go).
var denied = map[string]string{
	"home-pc":  "excluded host",
	"laptop-2": "excluded host",
	"laptop-1": "excluded host",
}

// restrictedOrgMarker in any host name marks a host of a restricted organisation.
const restrictedOrgMarker = "restricted-org"

// Names returns the compiled-in excluded names, sorted.
func Names() []string {
	out := make([]string, 0, len(denied))
	for n := range denied {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Reason codes: short, stable, machine-readable; a reader may switch on them.
// An owner_class rule uses the registry value itself as its code (for example
// "third-party-shared" or "employer-managed").
const (
	CodeCompiledIn           = "compiled-in"            // a compiled-in placement-exclusion name
	CodeRestrictedOrg        = "restricted-org"         // a name containing "restricted-org"
	CodeOwnerMissing         = "owner-class-missing"    // registry row without owner_class
	CodeScopeWork            = "scope-work"             // registry scope work
	CodeRestrictedOrgContent = "restricted-org-content" // registry receives restricted-org content
	CodeNoRegistryRow        = "no-registry-row"        // registry loaded, host not in it
)

// Reason is the verdict for one excluded host: Code is the primary rule that
// fired (the first of name, owner_class, scope, content), Text is the full
// human reason, the same string Check returns.
type Reason struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// nameRule checks one name against the compiled-in rules.
func nameRule(name string) (code, text string, ok bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return "", "", false
	}
	if why, ok := denied[n]; ok {
		return CodeCompiledIn, "excluded: " + n + " (" + why + ")", true
	}
	if strings.Contains(n, restrictedOrgMarker) || strings.Contains(n, "restricted-tenant") || strings.Contains(n, "restrictedorg") {
		return CodeRestrictedOrg, "excluded: " + n + " (restricted-organisation host)", true
	}
	return "", "", false
}

// nameReason checks one name against the compiled-in rules.
func nameReason(name string) (string, bool) {
	_, text, ok := nameRule(name)
	return text, ok
}

// codeSafe lowercases an owner_class value into a code of [a-z0-9-].
func codeSafe(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		}
		return '-'
	}, strings.ToLower(strings.TrimSpace(s)))
}

// Static checks a host's own names (hid, registry_name, ssh alias) against
// the compiled-in rules. It needs no registry and is what the launcher checks.
func Static(h model.Host) (string, bool) {
	r, ok := StaticReason(h)
	return r.Text, ok
}

// StaticReason is Static with the reason code.
func StaticReason(h model.Host) (Reason, bool) {
	for _, n := range []string{h.Hid, h.RegistryName, h.SSHAlias} {
		if c, t, ok := nameRule(n); ok {
			return Reason{Code: c, Text: t}, true
		}
	}
	return Reason{}, false
}

// Policy is the exclusion with registry facts added. The zero value is the
// compiled-in rules alone; it never excludes less than Static.
type Policy struct {
	byHid  map[string]string // hid -> reason, from registry rows
	code   map[string]string // hid -> primary reason code
	known  map[string]bool   // hids with a registry row
	loaded bool
}

// FromRegistry builds the policy from the registry rows, read-only. Each row
// is excluded when any of its names hits a compiled-in rule, or its
// owner_class is not personal, or its scope is work, or it receives restricted-org
// content.
func FromRegistry(hosts []model.RegistryHost) Policy {
	p := Policy{byHid: map[string]string{}, code: map[string]string{}, known: map[string]bool{}, loaded: true}
	for _, h := range hosts {
		p.known[h.Hid] = true
		var rs, codes []string
		names := append([]string{h.Hid, h.RegistryName, h.SSHAlias}, h.Aliases...)
		for _, n := range names {
			if c, r, ok := nameRule(n); ok {
				rs = append(rs, r)
				codes = append(codes, c)
				break
			}
		}
		switch oc := strings.ToLower(strings.TrimSpace(h.OwnerClass)); oc {
		case "personal":
		case "":
			rs = append(rs, "excluded: owner_class missing")
			codes = append(codes, CodeOwnerMissing)
		default:
			rs = append(rs, "excluded: owner_class "+oc)
			codes = append(codes, codeSafe(oc))
		}
		if strings.EqualFold(strings.TrimSpace(h.Scope), "work") {
			rs = append(rs, "excluded: scope work")
			codes = append(codes, CodeScopeWork)
		}
		for _, c := range h.ContentClasses {
			if strings.EqualFold(strings.TrimSpace(c), restrictedOrgMarker) {
				rs = append(rs, "excluded: receives restricted-org content")
				codes = append(codes, CodeRestrictedOrgContent)
				break
			}
		}
		if len(rs) > 0 {
			p.byHid[h.Hid] = strings.Join(rs, "; ")
			p.code[h.Hid] = codes[0]
		}
	}
	return p
}

// Check reports whether h is excluded and why. The compiled-in rules run
// first and always; registry facts can only add a reason.
func (p Policy) Check(h model.Host) (string, bool) {
	r, ok := p.Reason(h)
	return r.Text, ok
}

// Reason is Check with a stable code: the same verdict, never a different
// host set. The zero Reason with false means h is not excluded.
func (p Policy) Reason(h model.Host) (Reason, bool) {
	if r, ok := StaticReason(h); ok {
		return r, true
	}
	if t, ok := p.byHid[h.Hid]; ok {
		return Reason{Code: p.code[h.Hid], Text: t}, true
	}
	if p.loaded && !p.known[h.Hid] {
		return Reason{Code: CodeNoRegistryRow, Text: "excluded: no registry row (owner unknown)"}, true
	}
	return Reason{}, false
}

// Excluded returns the registry hids this policy excludes, sorted, with the
// reason for each; for the controller's startup log.
func (p Policy) Excluded() []string {
	out := make([]string, 0, len(p.byHid))
	for hid, r := range p.byHid {
		out = append(out, hid+" ("+r+")")
	}
	sort.Strings(out)
	return out
}
