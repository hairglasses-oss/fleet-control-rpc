package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

func TestAssociateNoHeartbeatExpectedAndStudioNegativeControl(t *testing.T) {
	const (
		ulaAssoc   = "fd7a:115c:a1e0::40"
		addrAssoc  = "[" + ulaAssoc + "]:41000"
		ulaOwner1  = "fd7a:115c:a1e0::41"
		addrOwner1 = "[" + ulaOwner1 + "]:41000"
	)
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
			Hid:            "studio-host-5",
			RegistryName:   "studio-host-5",
			SSHAlias:       "studio-host-5",
			Aliases:        []string{"node-5", "workstation-alpha"},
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
			Hid:            "owner-host-2",
			RegistryName:   "owner-wsl-2",
			SSHAlias:       "owner-wsl-2",
			Aliases:        []string{"owner-dev-2"},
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
			Hid:            "assoc-peer",
			RegistryName:   "assoc-peer-wsl",
			SSHAlias:       "assoc-peer-wsl",
			Person:         "associate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio"},
			Transports:     []string{"peer-mail", "ssh"},
		},
		{
			Hid:            "assoc-tier-only",
			RegistryName:   "assoc-tier-only",
			SSHAlias:       "assoc-tier-only",
			Tier:           "associate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio"},
			Transports:     []string{"ssh"},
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
		{
			Hid:            "restricted-org-assoc",
			RegistryName:   "restricted-org-assoc",
			SSHAlias:       "restricted-org-assoc",
			Person:         "associate",
			Tier:           "associate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio", "restricted-org"},
			Transports:     []string{"peer-mail", "ssh"},
		},
		{
			Hid:            "laptop-1",
			RegistryName:   "laptop-1",
			SSHAlias:       "laptop-1",
			Person:         "associate",
			Tier:           "associate",
			OwnerClass:     "third-party-shared",
			Scope:          "studio",
			ContentClasses: []string{"studio"},
			Transports:     []string{"peer-mail", "ssh"},
		},
	}

	pol := TeammatesFromRegistry(regHosts)
	if !pol.IsAssociate("assoc-peer") || pol.Tier("assoc-peer") != "associate" || !pol.NoHeartbeatExpected("assoc-peer") {
		t.Fatalf("assoc-peer associate policy = associate:%v tier:%q noHB:%v", pol.IsAssociate("assoc-peer"), pol.Tier("assoc-peer"), pol.NoHeartbeatExpected("assoc-peer"))
	}
	if !pol.IsAssociate("assoc-tier-only") || !pol.NoHeartbeatExpected("assoc-tier-only") || pol.PeerMailAllowed("assoc-tier-only") {
		t.Fatalf("assoc-tier-only policy = associate:%v noHB:%v peerMail:%v", pol.IsAssociate("assoc-tier-only"), pol.NoHeartbeatExpected("assoc-tier-only"), pol.PeerMailAllowed("assoc-tier-only"))
	}
	for _, nonAssoc := range []string{"node-2", "studio-host-5", "owner-host-2", "owner-dev-1", "owner-dev-3", "fenced-host-1", "restricted-org-assoc", "laptop-1"} {
		if pol.IsAssociate(nonAssoc) || pol.NoHeartbeatExpected(nonAssoc) || pol.Tier(nonAssoc) != "" {
			t.Fatalf("%s unexpectedly marked associate/no-heartbeat-expected", nonAssoc)
		}
	}

	r, st := realStoreRig(t, &fakeLauncher{})
	ctx := context.Background()
	for _, rh := range regHosts {
		if rh.Hid == "node-2" {
			continue
		}
		if err := st.EnsureHost(ctx, rh, t0); err != nil {
			t.Fatalf("EnsureHost(%s): %v", rh.Hid, err)
		}
	}
	r.srv.Exclude = exclude.FromRegistry(regHosts)
	r.srv.Teammates = pol
	r.srv.Aliases = RegistryAliases(regHosts)

	wt := StaticWhois{}
	for k, v := range whoisTable {
		wt[k] = v
	}
	wt[ulaAssoc] = Node{Name: "assoc-peer-wsl", Tags: []string{"tag:wsl"}, IP: ulaAssoc}
	wt[ulaOwner1] = Node{Name: "owner-wsl-1", Tags: []string{"tag:" + model.TagAgentHost, "tag:wsl"}, IP: ulaOwner1}
	r.srv.Whois = wt
	r.h = r.srv.Handler()

	wHosts := r.do("GET", "/v1/hosts", addrAssoc, nil)
	if wHosts.Code != http.StatusOK {
		t.Fatalf("GET /v1/hosts from assoc-peer-wsl: %d %s", wHosts.Code, wHosts.Body.String())
	}
	var hdoc struct {
		Hosts []map[string]any `json:"hosts"`
	}
	if err := json.Unmarshal(wHosts.Body.Bytes(), &hdoc); err != nil {
		t.Fatal(err)
	}
	byHid := map[string]map[string]any{}
	for _, row := range hdoc.Hosts {
		byHid[row["hid"].(string)] = row
	}

	for _, assocHid := range []string{"assoc-peer", "assoc-tier-only"} {
		row := byHid[assocHid]
		if row == nil {
			t.Fatalf("%s missing from /v1/hosts", assocHid)
		}
		if row["tier"] != "associate" || row["heartbeat_status"] != model.LiveNoHeartbeatExpected || row["liveness"] != model.LiveNoHeartbeatExpected {
			t.Fatalf("%s /v1/hosts row = %v, want tier=associate heartbeat_status=no-heartbeat-expected liveness=no-heartbeat-expected", assocHid, row)
		}
	}

	for _, studioHid := range []string{"studio-host-5", "owner-host-2", "owner-dev-1", "owner-dev-3"} {
		row := byHid[studioHid]
		if row == nil {
			t.Fatalf("%s missing from /v1/hosts", studioHid)
		}
		if row["liveness"] != model.LiveNever {
			t.Fatalf("studio host %s without heartbeat got liveness=%v, want %q", studioHid, row["liveness"], model.LiveNever)
		}
		if _, hasTier := row["tier"]; hasTier {
			t.Fatalf("studio host %s must omit tier, got %v", studioHid, row["tier"])
		}
		if _, hasHBStatus := row["heartbeat_status"]; hasHBStatus {
			t.Fatalf("studio host %s must omit heartbeat_status, got %v", studioHid, row["heartbeat_status"])
		}
	}

	wBeatFence := r.do("POST", "/v1/hosts/assoc-peer/heartbeat", addrAssoc, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "assoc-peer", NProc: 4})
	if wBeatFence.Code != http.StatusForbidden || !strings.Contains(wBeatFence.Body.String(), "teammate capability fence") {
		t.Fatalf("POST /v1/hosts/assoc-peer/heartbeat from assoc-peer-wsl: got %d %s, want 403 teammate capability fence", wBeatFence.Code, wBeatFence.Body.String())
	}

	wOwner1HB := r.do("POST", "/v1/hosts/owner-dev-1/heartbeat", addrOwner1, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "owner-dev-1", NProc: 4})
	if wOwner1HB.Code == http.StatusForbidden && strings.Contains(wOwner1HB.Body.String(), "teammate capability fence") {
		t.Fatalf("promoted owner owner-dev-1 hit teammate capability fence: %d %s", wOwner1HB.Code, wOwner1HB.Body.String())
	}

	wFleet := r.do("GET", "/v1/fleet", addrNode2, nil)
	if wFleet.Code != http.StatusOK {
		t.Fatalf("GET /v1/fleet: %d %s", wFleet.Code, wFleet.Body.String())
	}
	var fdoc struct {
		Counts struct {
			Never int `json:"never"`
		} `json:"counts"`
		Hosts []map[string]any `json:"hosts"`
	}
	if err := json.Unmarshal(wFleet.Body.Bytes(), &fdoc); err != nil {
		t.Fatal(err)
	}
	fleetByHid := map[string]map[string]any{}
	for _, row := range fdoc.Hosts {
		fleetByHid[row["hid"].(string)] = row
	}
	pFleet := fleetByHid["assoc-peer"]
	if pFleet["tier"] != "associate" || pFleet["heartbeat_status"] != model.LiveNoHeartbeatExpected || pFleet["freshness"] != model.LiveNoHeartbeatExpected || pFleet["liveness"] != model.LiveNoHeartbeatExpected {
		t.Fatalf("assoc-peer /v1/fleet row = %v", pFleet)
	}
	if fleetByHid["studio-host-5"]["freshness"] != "NEVER" || fleetByHid["studio-host-5"]["liveness"] != model.LiveNever {
		t.Fatalf("studio host studio-host-5 /v1/fleet row = %v, want NEVER", fleetByHid["studio-host-5"])
	}
	if fleetByHid["owner-host-2"]["liveness"] != model.LiveNever || fleetByHid["owner-dev-1"]["liveness"] == model.LiveNever {
		t.Fatalf("unexpected promoted owner liveness: owner-dev-2=%v owner-dev-1=%v", fleetByHid["owner-host-2"], fleetByHid["owner-dev-1"])
	}
	if fdoc.Counts.Never != 7 {
		t.Fatalf("fleet counts.never = %d, want 7 (node-2, studio-host-5, owner-host-2, owner-dev-3, fenced-host-1, restricted-org-assoc, laptop-1; owner-dev-1 received heartbeat and associate hosts excluded from never)", fdoc.Counts.Never)
	}
}

func TestStudioHost5AliasCanonicalWritesAndSupersededSnapshot(t *testing.T) {
	const (
		ulaNode5  = "fd7a:115c:a1e0::5"
		addrNode5 = "[" + ulaNode5 + "]:41000"
	)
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
			Hid:            "studio-host-5",
			RegistryName:   "studio-host-5",
			SSHAlias:       "studio-host-5",
			Aliases:        []string{"node-5", "workstation-alpha"},
			Person:         "operator",
			OwnerClass:     "personal",
			Scope:          "personal",
			ContentClasses: []string{"studio"},
			Transports:     []string{"ssh"},
		},
	}

	r, st := realStoreRig(t, &fakeLauncher{})
	ctx := context.Background()

	oldHeartbeat := t0.Add(-2 * time.Hour)
	if err := st.EnsureHost(ctx, model.RegistryHost{Hid: "workstation-alpha", RegistryName: "workstation-alpha", SSHAlias: "workstation-alpha", Platform: "Linux"}, oldHeartbeat); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Renew(ctx, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "workstation-alpha", NProc: 8}, oldHeartbeat); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceSessions(ctx, "workstation-alpha", model.SessionsBody{
		Schema:     model.SchemaSessions,
		Host:       "workstation-alpha",
		ObservedAt: oldHeartbeat,
		Sessions:   []model.Session{{SessionID: "stale-workstation-alpha-sess", Tool: "claude", Inbox: "uds", SeenAt: oldHeartbeat}},
	}, oldHeartbeat); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureHost(ctx, model.RegistryHost{Hid: "node-9-new", RegistryName: "node-9-new", SSHAlias: "node-9-new", Platform: "Linux"}, oldHeartbeat); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureHost(ctx, regHosts[1], t0); err != nil {
		t.Fatal(err)
	}
	folds, err := st.FoldRegistryAliases(ctx, regHosts, t0)
	if err != nil {
		t.Fatal(err)
	}
	sawKeptAlpha := false
	for _, f := range folds {
		if f.Hid == "workstation-alpha" && f.Action == "kept" {
			sawKeptAlpha = true
		}
	}
	if !sawKeptAlpha {
		t.Fatalf("expected FoldRegistryAliases to keep historical workstation-alpha row, got %+v", folds)
	}

	r.srv.Exclude = exclude.FromRegistry(regHosts)
	r.srv.Aliases = RegistryAliases(regHosts)
	r.srv.Teammates = TeammatesFromRegistry(regHosts)

	wt := StaticWhois{}
	for k, v := range whoisTable {
		wt[k] = v
	}
	wt[ulaNode5] = Node{Name: "studio-host-5", Tags: []string{"tag:agent-host"}, IP: ulaNode5}
	r.srv.Whois = wt
	r.h = r.srv.Handler()

	wSpoof := r.do("POST", "/v1/hosts/workstation-alpha/heartbeat", addrNode2, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "workstation-alpha", NProc: 16})
	if wSpoof.Code != http.StatusForbidden || !strings.Contains(wSpoof.Body.String(), "name mismatch") {
		t.Fatalf("spoofed node node-2 on /v1/hosts/workstation-alpha/heartbeat: got %d %s, want 403 name mismatch", wSpoof.Code, wSpoof.Body.String())
	}

	wBadBody := r.do("POST", "/v1/hosts/workstation-alpha/heartbeat", addrNode5, agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", NProc: 16})
	if wBadBody.Code != http.StatusBadRequest || !strings.Contains(wBadBody.Body.String(), "hid does not match path") {
		t.Fatalf("mismatched body hid on /v1/hosts/workstation-alpha/heartbeat: got %d %s, want 400", wBadBody.Code, wBadBody.Body.String())
	}

	wBadSessBody := r.do("PUT", "/v1/hosts/workstation-alpha/sessions", addrNode5, model.SessionsBody{
		Schema:     model.SchemaSessions,
		Host:       "node-2",
		ObservedAt: t0,
	})
	if wBadSessBody.Code != http.StatusBadRequest || !strings.Contains(wBadSessBody.Body.String(), "host does not match path") {
		t.Fatalf("mismatched body host on /v1/hosts/workstation-alpha/sessions: got %d %s, want 400", wBadSessBody.Code, wBadSessBody.Body.String())
	}

	rep := agent.HostReport{
		Schema: agent.SchemaHost,
		Hid:    "workstation-alpha",
		Tag:    model.TagAgentHost,
		Report: probe.Report{
			Schema:     probe.Schema,
			Host:       "workstation-alpha",
			ObservedAt: t0,
			Seats:      probe.Seats{Count: 4},
			Facts:      map[string]string{"agent_version": "v-node-5-live"},
			Labels: []probe.Label{
				{Axis: "cpu", Value: "std", State: probe.StateObserved},
				{Axis: "host", Value: "alwayson", State: probe.StateObserved},
			},
		},
	}
	if w := r.do("PUT", "/v1/hosts/workstation-alpha", addrNode5, rep); w.Code != http.StatusNoContent {
		t.Fatalf("PUT /v1/hosts/workstation-alpha: got %d %s, want 204", w.Code, w.Body.String())
	}

	for _, alias := range []string{"workstation-alpha", "node-5"} {
		hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: alias, NProc: 16, Load1: 1.5}
		if w := r.do("POST", "/v1/hosts/"+alias+"/heartbeat", addrNode5, hb); w.Code != http.StatusOK {
			t.Fatalf("POST /v1/hosts/%s/heartbeat: got %d %s, want 200", alias, w.Code, w.Body.String())
		}
	}

	sessBody := model.SessionsBody{
		Schema:     model.SchemaSessions,
		Host:       "workstation-alpha",
		ObservedAt: t0,
		Sessions: []model.Session{
			{SessionID: "live-node-5-sess", Name: "node-5-worker", Tool: "claude", Inbox: "uds", SeenAt: t0},
		},
	}
	if w := r.do("PUT", "/v1/hosts/workstation-alpha/sessions", addrNode5, sessBody); w.Code != http.StatusNoContent {
		t.Fatalf("PUT /v1/hosts/workstation-alpha/sessions: got %d %s, want 204", w.Code, w.Body.String())
	}

	provBody := model.ProvidersBody{
		Schema:     model.SchemaProviders,
		Host:       "node-5",
		ObservedAt: t0,
		Providers: map[string]model.ProviderBlock{
			"claude": {Slots: []model.ProviderSlot{{Slot: "acct-05", State: "OK", ObservedAt: t0}}},
			"codex":  {Slots: []model.ProviderSlot{{Slot: "codex-acct-01", State: "OK", ObservedAt: t0}}},
		},
	}
	if w := r.do("PUT", "/v1/hosts/node-5/providers", addrNode5, provBody); w.Code != http.StatusNoContent {
		t.Fatalf("PUT /v1/hosts/node-5/providers: got %d %s, want 204", w.Code, w.Body.String())
	}

	spendBody := accounting.Report{
		Binding:    accounting.Binding{Provider: "claude", AccountSlot: "acct-01", SessionID: "spend-s1"},
		ObservedAt: t0,
		Native:     json.RawMessage(`{"type":"result","session_id":"spend-s1","total_cost_usd":1.25}`),
	}
	if w := r.do("POST", "/v1/hosts/workstation-alpha/spend", addrNode2, spendBody); w.Code != http.StatusForbidden {
		t.Fatalf("spoofed POST /v1/hosts/workstation-alpha/spend: got %d %s, want 403", w.Code, w.Body.String())
	}
	if w := r.do("POST", "/v1/hosts/workstation-alpha/spend", addrNode5, spendBody); w.Code != http.StatusNotFound {
		t.Fatalf("POST /v1/hosts/workstation-alpha/spend auth+canonical dispatch: got %d %s, want 404", w.Code, w.Body.String())
	}
	if w := r.do("POST", "/v1/hosts/node-5/drain", addrNode2, map[string]any{"reason": "maint"}); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not active") {
		t.Fatalf("POST /v1/hosts/node-5/drain canonical lookup: got %d %s, want 409 not active", w.Code, w.Body.String())
	}

	wHosts := r.do("GET", "/v1/hosts", addrNode2, nil)
	if wHosts.Code != http.StatusOK {
		t.Fatalf("GET /v1/hosts: %d %s", wHosts.Code, wHosts.Body.String())
	}
	var hdoc struct {
		Hosts []struct {
			Hid          string        `json:"hid"`
			TailnetIP    string        `json:"tailnet_ip"`
			Liveness     string        `json:"liveness"`
			AgentVersion string        `json:"agent_version"`
			Excluded     bool          `json:"excluded"`
			ExcludedCode string        `json:"excluded_code"`
			Sessions     []sessionView `json:"sessions"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(wHosts.Body.Bytes(), &hdoc); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, h := range hdoc.Hosts {
		seen[h.Hid] = true
		if h.Hid == "studio-host-5" {
			if h.Liveness != model.LiveFresh || h.TailnetIP != ulaNode5 || h.AgentVersion != "v-node-5-live" || h.Excluded {
				t.Fatalf("studio-host-5 /v1/hosts = %+v, want FRESH with tailnet_ip=%s", h, ulaNode5)
			}
			if len(h.Sessions) != 1 || h.Sessions[0].SessionID != "live-node-5-sess" {
				t.Fatalf("studio-host-5 sessions = %+v, want [live-node-5-sess]", h.Sessions)
			}
		}
		if h.Hid == "node-9-new" && (!h.Excluded || h.ExcludedCode != exclude.CodeNoRegistryRow) {
			t.Fatalf("node-9-new must stay visible as no-registry-row, got %+v", h)
		}
	}
	if seen["workstation-alpha"] {
		t.Fatalf("superseded no-registry-row alias row workstation-alpha must not appear in /v1/hosts: %+v", hdoc.Hosts)
	}
	if !seen["studio-host-5"] || !seen["node-9-new"] {
		t.Fatalf("expected studio-host-5 and node-9-new in /v1/hosts, got %v", seen)
	}

	for _, q := range []string{"studio-host-5", "node-5", "workstation-alpha", "WORKSTATION-ALPHA"} {
		resDoc := getDoc(t, r, "/v1/resolve?name="+q, addrMobile, http.StatusOK)
		if resDoc["match"] != "one" {
			t.Fatalf("resolve(%q) = %v, want match=one", q, resDoc)
		}
		hostObj := resDoc["host"].(map[string]any)
		if hostObj["hid"] != "studio-host-5" {
			t.Fatalf("resolve(%q) hid = %v, want studio-host-5", q, hostObj["hid"])
		}
	}

	for _, q := range []string{"studio-host-5", "node-5", "workstation-alpha"} {
		sDoc := getDoc(t, r, "/v1/sessions?hid="+q, addrMobile, http.StatusOK)
		rows := sDoc["sessions"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["session_id"] != "live-node-5-sess" {
			t.Fatalf("/v1/sessions?hid=%s = %v, want live-node-5-sess", q, sDoc)
		}
	}

	ambig := AliasIndex{"node-1": {"shared"}, "node-3": {"shared"}}
	if got := ambig.Canonical("shared"); got != "shared" {
		t.Fatalf("ambiguous alias Canonical(shared) = %q, want shared", got)
	}
}
