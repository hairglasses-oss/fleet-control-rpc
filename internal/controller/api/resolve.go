package api

import (
	"net/http"
	"sort"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// SchemaResolve is the GET /v1/resolve document schema.
const SchemaResolve = "fleet.resolve.v1"

// Resolve outcomes.
const (
	resolveOne       = "one"
	resolveNone      = "none"
	resolveAmbiguous = "ambiguous"
)

// Fields a name can match, strongest first. The first four are the order the
// completion notifier's hostFor uses; registry aliases come after the ssh
// alias, then the first label of the MagicDNS name.
const (
	matchHid      = "hid"
	matchRegistry = "registry_name"
	matchSSHAlias = "ssh_alias"
	matchAlias    = "alias"
	matchMagicDNS = "magicdns_label"
)

var resolveOrder = []string{matchHid, matchRegistry, matchSSHAlias, matchAlias, matchMagicDNS}

type resolveHost struct {
	Hid          string   `json:"hid"`
	RegistryName string   `json:"registry_name"`
	SSHAlias     string   `json:"ssh_alias"`
	Aliases      []string `json:"aliases"`
	Tag          string   `json:"tag"`
	State        string   `json:"state"`
	MagicDNS     string   `json:"magicdns"`
	TailnetIP    string   `json:"tailnet_ip"`
}

type resolveDoc struct {
	Schema    string       `json:"schema"`
	Name      string       `json:"name"`
	Match     string       `json:"match"`      // one | none | ambiguous
	MatchedOn *string      `json:"matched_on"` // null when none
	Host      *resolveHost `json:"host"`
	// Candidates lists the hids that match at the strongest matching field;
	// set only when match is ambiguous.
	Candidates []string `json:"candidates"`
}

const maxResolveName = 253

// matchFields lists every field of h that name equals, case-insensitively.
func (s *Server) matchFields(h model.Host, name string) []string {
	eq := func(v string) bool {
		v = strings.TrimSpace(v)
		return v != "" && strings.EqualFold(v, name)
	}
	var out []string
	if eq(h.Hid) {
		out = append(out, matchHid)
	}
	if eq(h.RegistryName) {
		out = append(out, matchRegistry)
	}
	if eq(h.SSHAlias) {
		out = append(out, matchSSHAlias)
	}
	for _, a := range s.Aliases.For(h.Hid) {
		if eq(a) {
			out = append(out, matchAlias)
			break
		}
	}
	if first, _, _ := strings.Cut(strings.TrimSpace(h.MagicDNS), "."); eq(first) {
		out = append(out, matchMagicDNS)
	}
	return out
}

// resolveName finds the host a name refers to. The strongest field with any
// match decides: one host there is "one"; several distinct hosts there is
// "ambiguous" and no host is chosen. A weaker field is consulted only when no
// stronger one matched anything.
func (s *Server) resolveName(snaps []model.HostSnapshot, name string) resolveDoc {
	doc := resolveDoc{Schema: SchemaResolve, Name: name, Match: resolveNone, Candidates: []string{}}
	byField := map[string][]model.Host{}
	for _, sn := range snaps {
		for _, f := range s.matchFields(sn.Host, name) {
			byField[f] = append(byField[f], sn.Host)
		}
	}
	for _, f := range resolveOrder {
		hs := byField[f]
		if len(hs) == 0 {
			continue
		}
		mf := f
		doc.MatchedOn = &mf
		if len(hs) == 1 {
			h := hs[0]
			doc.Match = resolveOne
			al := s.Aliases.For(h.Hid)
			if al == nil {
				al = []string{}
			}
			doc.Host = &resolveHost{
				Hid: h.Hid, RegistryName: h.RegistryName, SSHAlias: h.SSHAlias, Aliases: al,
				Tag: "tag:" + h.Tag, State: h.State, MagicDNS: h.MagicDNS, TailnetIP: h.TailnetIP,
			}
			return doc
		}
		doc.Match = resolveAmbiguous
		for _, h := range hs {
			doc.Candidates = append(doc.Candidates, h.Hid)
		}
		sort.Strings(doc.Candidates)
		return doc
	}
	return doc
}

// handleResolve answers "which fleet host is this name". It reads only.
func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	if bad := unknownParam(r, "name"); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	vs := r.URL.Query()["name"]
	if len(vs) != 1 {
		writeErr(w, http.StatusBadRequest, "name is required (one value)")
		return
	}
	name := strings.TrimSpace(vs[0])
	if name == "" || len(name) > maxResolveName || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		writeErr(w, http.StatusBadRequest, "name must be 1 to 253 characters, no control characters")
		return
	}
	snaps, err := s.visibleSnapshots(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.resolveName(snaps, name))
}
