package api

import (
	"sort"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// AliasIndex is hid -> the registry aliases of that host (registry/hosts.yaml
// "aliases", read-only). /v1/hosts publishes them as "aliases" so a
// relay can resolve an old host name (for example a hostname a host had before
// it was re-provisioned) to the host the registry files it under. It only adds
// names a host answers to; it never changes exclusion: the placement-exclusion verdict on the
// same row still governs, and the relay checks every alias against the
// compiled-in rules too.
type AliasIndex map[string][]string

// RegistryAliases builds the index from the registry rows. Empty aliases and
// aliases equal (case-insensitively) to the host's own hid or registry_name are
// dropped, duplicates are folded, and each list is sorted, so the published
// document is stable.
func RegistryAliases(hosts []model.RegistryHost) AliasIndex {
	idx := AliasIndex{}
	for _, h := range hosts {
		seen := map[string]bool{
			strings.ToLower(strings.TrimSpace(h.Hid)):          true,
			strings.ToLower(strings.TrimSpace(h.RegistryName)): true,
		}
		var out []string
		for _, a := range h.Aliases {
			a = strings.TrimSpace(a)
			k := strings.ToLower(a)
			if a == "" || seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, a)
		}
		if len(out) == 0 {
			continue
		}
		sort.Strings(out)
		idx[h.Hid] = append(idx[h.Hid], out...)
	}
	return idx
}

// Has reports whether name is one of hid's registry aliases, compared like the
// registry name (case-insensitively, surrounding space ignored). An empty name
// is never an alias, and a nil index has none.
func (a AliasIndex) Has(hid, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, al := range a[hid] {
		if strings.EqualFold(al, name) {
			return true
		}
	}
	return false
}

// For returns a copy of hid's aliases, nil when it has none.
func (a AliasIndex) For(hid string) []string {
	if len(a[hid]) == 0 {
		return nil
	}
	return append([]string(nil), a[hid]...)
}

func (a AliasIndex) Canonical(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || len(a) == 0 {
		return name
	}
	for hid := range a {
		if strings.EqualFold(hid, name) {
			return hid
		}
	}
	var matches []string
	for hid := range a {
		if a.Has(hid, name) {
			matches = append(matches, hid)
		}
	}
	if len(matches) != 1 {
		return name
	}
	return matches[0]
}
