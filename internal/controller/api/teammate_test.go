package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestTeammateCapabilityFenceAdmitsObserveAndBlocksAllMutations(t *testing.T) {
	regHosts := []model.RegistryHost{
		{
			Hid:            "node-2",
			RegistryName:   "studio-host-2",
			SSHAlias:       "studio-host-2",
			Person:         "operator",
			OwnerClass:     "personal",
			Scope:          "personal",
			ContentClasses: []string{"studio", "any"},
			Transports:     []string{"ssh"},
		},
		{
			Hid:            "assoc-consented",
			RegistryName:   "assoc-consented-wsl",
			SSHAlias:       "assoc-consented-wsl",
			Person:         "associate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio"},
			Transports:     []string{"peer-mail", "ssh"},
		},
		{
			Hid:            "assoc-observe",
			RegistryName:   "assoc-observe-wsl",
			SSHAlias:       "assoc-observe-wsl",
			Aliases:        []string{"assoc-observe-1"},
			Person:         "associate",
			Tier:           "associate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio"},
			Transports:     []string{"ssh"},
		},
		{
			Hid:            "owner-host-2",
			RegistryName:   "owner-wsl-2",
			SSHAlias:       "owner-wsl-2",
			Person:         "operator",
			OwnerClass:     "personal",
			Scope:          "personal",
			ContentClasses: []string{"studio"},
			Transports:     []string{"ssh"},
		},
		{
			Hid:            "owner-dev-1",
			RegistryName:   "owner-wsl-1",
			SSHAlias:       "owner-wsl-1",
			Person:         "operator",
			OwnerClass:     "personal",
			Scope:          "personal",
			ContentClasses: []string{"studio"},
			Transports:     []string{"ssh"},
		},
		{
			Hid:            "owner-dev-3",
			RegistryName:   "owner-wsl-3",
			SSHAlias:       "owner-wsl-3",
			Aliases:        []string{"owner-host-3"},
			Person:         "operator",
			OwnerClass:     "personal",
			Scope:          "personal",
			ContentClasses: []string{"studio"},
			Transports:     []string{"ssh"},
		},
		{
			Hid:            "home-pc",
			RegistryName:   "home-pc",
			SSHAlias:       "home-pc",
			Person:         "teammate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio"},
			Transports:     []string{"peer-mail", "ssh"},
		},
		{
			Hid:            "fenced-host-1",
			RegistryName:   "fenced-host-1",
			SSHAlias:       "fenced-host-1",
			Person:         "teammate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio"},
			Transports:     []string{"ssh"},
		},
	}

	tsULA := func(suf string) string {
		return strings.Join([]string{"fd7a", "115c", "a1e0", "", suf}, ":")
	}
	assocConsentedIP := tsULA("41")
	assocObserveWSLIP := tsULA("42")
	assocObserveWinIP := tsULA("43")
	ownerDev2IP := tsULA("44")
	ownerDev1IP := tsULA("45")
	ownerDev3IP := tsULA("46")
	guestHostIP := tsULA("77")
	fencedHostIP := tsULA("38")

	r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
	r.srv.Exclude = exclude.FromRegistry(regHosts)
	r.srv.Teammates = TeammatesFromRegistry(regHosts)
	r.store.snaps = append(
		r.store.snaps,
		model.HostSnapshot{
			Host: model.Host{
				Hid:          "assoc-consented",
				RegistryName: "assoc-consented-wsl",
				SSHAlias:     "assoc-consented-wsl",
				TailnetIP:    assocConsentedIP,
				Tag:          model.TagUnknown,
				State:        model.HostUnverified,
			},
		},
		model.HostSnapshot{
			Host: model.Host{
				Hid:          "assoc-observe",
				RegistryName: "assoc-observe-wsl",
				SSHAlias:     "assoc-observe-wsl",
				TailnetIP:    assocObserveWSLIP,
				Tag:          model.TagUnknown,
				State:        model.HostUnverified,
			},
		},
		model.HostSnapshot{
			Host: model.Host{
				Hid:          "owner-host-2",
				RegistryName: "owner-wsl-2",
				SSHAlias:     "owner-wsl-2",
				TailnetIP:    ownerDev2IP,
				Tag:          model.TagAgentHost,
				State:        model.HostActive,
			},
		},
	)
	wt := StaticWhois{}
	for k, v := range whoisTable {
		wt[k] = v
	}
	wt[assocConsentedIP] = Node{Name: "assoc-consented-wsl", Tags: []string{"tag:wsl"}, IP: assocConsentedIP}
	wt[assocObserveWSLIP] = Node{Name: "assoc-observe-wsl", Tags: []string{"tag:wsl"}, IP: assocObserveWSLIP}
	wt[assocObserveWinIP] = Node{Name: "assoc-observe-1", IP: assocObserveWinIP}
	wt[ownerDev2IP] = Node{Name: "owner-wsl-2", Tags: []string{"tag:" + model.TagAgentHost, "tag:wsl"}, IP: ownerDev2IP}
	wt[ownerDev1IP] = Node{Name: "owner-wsl-1", Tags: []string{"tag:" + model.TagAgentHost, "tag:wsl"}, IP: ownerDev1IP}
	wt[ownerDev3IP] = Node{Name: "owner-wsl-3", Tags: []string{"tag:" + model.TagAgentHost, "tag:wsl"}, IP: ownerDev3IP}
	wt[guestHostIP] = Node{Name: "home-pc", IP: guestHostIP}
	wt[fencedHostIP] = Node{Name: "fenced-host-1", IP: fencedHostIP}
	r.srv.Whois = wt
	r.h = r.srv.Handler()

	allowedGets := []string{
		"/v1/healthz",
		"/v1/hosts",
		"/v1/advise",
		"/v1/sessions",
		"/v1/resolve?name=node-2",
	}
	associateCallers := []struct {
		label string
		addr  string
	}{
		{"assoc-consented-wsl", "[" + assocConsentedIP + "]:41000"},
		{"assoc-observe-wsl", "[" + assocObserveWSLIP + "]:41000"},
		{"assoc-observe-1", "[" + assocObserveWinIP + "]:41000"},
	}
	for _, caller := range associateCallers {
		for _, path := range allowedGets {
			w := r.do("GET", path, caller.addr, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s from %s: got %d %s, want 200", path, caller.label, w.Code, w.Body.String())
			}
		}
		wSvc := r.do("GET", "/v1/services", caller.addr, nil)
		if wSvc.Code == http.StatusForbidden {
			t.Fatalf("GET /v1/services from %s: got 403 %s, want admitted past capability fence", caller.label, wSvc.Body.String())
		}
	}

	wHosts := r.do("GET", "/v1/hosts", "["+assocObserveWSLIP+"]:41000", nil)
	var doc struct {
		Hosts []struct {
			Hid             string `json:"hid"`
			Excluded        bool   `json:"excluded"`
			ExcludedCode    string `json:"excluded_code"`
			PeerMailAllowed bool   `json:"peer_mail_allowed"`
			Tier            string `json:"tier"`
			HeartbeatStatus string `json:"heartbeat_status"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(wHosts.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	foundConsented := false
	foundObserve := false
	for _, h := range doc.Hosts {
		if h.Hid == "assoc-consented" {
			foundConsented = true
			if !h.Excluded || h.ExcludedCode != "third-party-shared" || !h.PeerMailAllowed || h.Tier != "associate" || h.HeartbeatStatus != "no-heartbeat-expected" {
				t.Fatalf("assoc-consented host view = %+v, want associate third-party-shared peer_mail_allowed=true", h)
			}
		}
		if h.Hid == "assoc-observe" {
			foundObserve = true
			if !h.Excluded || h.ExcludedCode != "third-party-shared" || h.PeerMailAllowed || h.Tier != "associate" || h.HeartbeatStatus != "no-heartbeat-expected" {
				t.Fatalf("assoc-observe host view = %+v, want associate third-party-shared peer_mail_allowed=false", h)
			}
		}
	}
	if !foundConsented || !foundObserve {
		t.Fatalf("associate rows missing from /v1/hosts: consented=%v observe=%v", foundConsented, foundObserve)
	}

	for _, owner := range []struct{ label, addr string }{
		{"owner-wsl-2", "[" + ownerDev2IP + "]:41000"},
		{"owner-wsl-1", "[" + ownerDev1IP + "]:41000"},
		{"owner-wsl-3", "[" + ownerDev3IP + "]:41000"},
	} {
		wFleet := r.do("GET", "/v1/fleet", owner.addr, nil)
		if wFleet.Code != http.StatusOK {
			t.Fatalf("GET /v1/fleet from promoted owner %s: got %d %s, want 200", owner.label, wFleet.Code, wFleet.Body.String())
		}
	}

	deniedRoutes := []struct {
		method, path, body string
	}{
		{"GET", "/v1/sessions/memory", ""},
		{"GET", "/v1/accounting/sessions", ""},
		{"GET", "/v1/accounting/reconcile", ""},
		{"GET", "/v1/fleet", ""},
		{"GET", "/v1/placements", ""},
		{"GET", "/metrics", ""},
		{"GET", "/v1/mailbox/sess-1", ""},
		{"POST", "/v1/mailbox/sess-1/ack", "{}"},
		{"POST", "/v1/run", ""},
		{"POST", "/v1/halt", "{}"},
		{"PUT", "/v1/hosts/node-2", "{}"},
		{"PUT", "/v1/hosts/assoc-consented", "{}"},
		{"PUT", "/v1/hosts/assoc-observe", "{}"},
		{"PUT", "/v1/hosts/assoc-consented/sessions", "{}"},
		{"PUT", "/v1/hosts/assoc-observe/sessions", "{}"},
		{"PUT", "/v1/hosts/assoc-consented/providers", "{}"},
		{"POST", "/v1/hosts/node-2/drain", "{}"},
		{"POST", "/v1/hosts/node-2/spend", "{}"},
	}
	for _, caller := range associateCallers {
		for _, rt := range deniedRoutes {
			var body any
			if rt.path == "/v1/run" {
				body = runReq(nil)
			} else if rt.body != "" {
				body = rt.body
			}
			w := r.do(rt.method, rt.path, caller.addr, body)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "teammate capability fence") {
				t.Fatalf("%s %s from %s: got %d %s, want 403 teammate capability fence", rt.method, rt.path, caller.label, w.Code, w.Body.String())
			}
		}
	}

	for _, badAddr := range []string{"[" + guestHostIP + "]:41000", "[" + fencedHostIP + "]:41000"} {
		w := r.do("GET", "/v1/hosts", badAddr, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("GET /v1/hosts from %s: got %d, want 403", badAddr, w.Code)
		}
	}
}

func TestDefaultTeammatePolicyAdmitsOwnerWSLAndRefusesTaintedRegistryOverride(t *testing.T) {
	emptyPol := TeammatesFromRegistry(nil)
	for _, ownerNode := range []Node{
		{Name: "owner-wsl-2", Tags: []string{"tag:wsl"}},
		{Name: "owner-wsl-1", Tags: []string{"tag:wsl"}},
		{Name: "owner-wsl-3", Tags: []string{"tag:wsl"}},
		{Name: "owner-wsl-3.example.invalid.", Tags: []string{"tag:wsl"}},
		{Name: "owner-host-3"},
	} {
		if hid, ok := emptyPol.MatchNode(ownerNode); ok {
			t.Fatalf("promoted owner MatchNode(%+v) = (%q, true), want (\"\", false)", ownerNode, hid)
		}
	}
	if hid, ok := emptyPol.MatchNode(Node{Name: "custom-wsl", Tags: []string{"tag:wsl"}}); !ok || hid != "custom-wsl" {
		t.Fatalf("MatchNode(custom-wsl) = (%q, %v), want (\"custom-wsl\", true)", hid, ok)
	}

	tainted := TeammatesFromRegistry([]model.RegistryHost{
		{
			Hid:            "tainted-assoc",
			RegistryName:   "tainted-wsl",
			SSHAlias:       "tainted-wsl",
			Aliases:        []string{"tainted-1"},
			Person:         "associate",
			OwnerClass:     "employer-managed",
			Scope:          "work",
			ContentClasses: []string{"restricted-org"},
		},
	})
	for _, blockedNode := range []Node{
		{Name: "tainted-wsl", Tags: []string{"tag:wsl"}},
		{Name: "tainted-1", Tags: []string{"tag:wsl"}},
		{Name: "home-pc", Tags: []string{"tag:wsl"}},
	} {
		if hid, ok := tainted.MatchNode(blockedNode); ok {
			t.Fatalf("tainted MatchNode(%+v) = (%q, true), want denied", blockedNode, hid)
		}
	}
}

func TestDualTaggedTeammateCannotBypassCapabilityFence(t *testing.T) {
	regHosts := []model.RegistryHost{
		{
			Hid:            "node-2",
			RegistryName:   "studio-host-2",
			SSHAlias:       "studio-host-2",
			Person:         "operator",
			OwnerClass:     "personal",
			Scope:          "personal",
			ContentClasses: []string{"studio", "any"},
			Transports:     []string{"ssh"},
		},
		{
			Hid:            "teammate-wsl",
			RegistryName:   "teammate-wsl",
			SSHAlias:       "teammate-wsl",
			Person:         "associate",
			Tier:           "associate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio"},
			Transports:     []string{"ssh"},
		},
	}
	dualIP := strings.Join([]string{"fd7a", "115c", "a1e0", "", "99"}, ":")
	r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
	r.srv.Exclude = exclude.FromRegistry(regHosts)
	r.srv.Teammates = TeammatesFromRegistry(regHosts)
	wt := StaticWhois{}
	for k, v := range whoisTable {
		wt[k] = v
	}
	wt[dualIP] = Node{
		Name: "teammate-wsl",
		Tags: []string{"tag:" + model.TagAgentHost, "tag:wsl"},
		IP:   dualIP,
	}
	r.srv.Whois = wt
	r.h = r.srv.Handler()

	addr := "[" + dualIP + "]:41000"
	wOK := r.do("GET", "/v1/hosts", addr, nil)
	if wOK.Code != http.StatusOK {
		t.Fatalf("GET /v1/hosts from dual-tagged teammate: got %d %s, want 200", wOK.Code, wOK.Body.String())
	}

	for _, rt := range []struct {
		method string
		path   string
		body   any
	}{
		{"GET", "/v1/mailbox/sess-1", nil},
		{"POST", "/v1/mailbox/sess-1/ack", "{}"},
		{"GET", "/v1/fleet", nil},
		{"POST", "/v1/run", runReq(nil)},
	} {
		w := r.do(rt.method, rt.path, addr, rt.body)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "teammate capability fence") {
			t.Fatalf("%s %s from dual-tagged teammate: got %d %s, want 403 teammate capability fence", rt.method, rt.path, w.Code, w.Body.String())
		}
	}
}
