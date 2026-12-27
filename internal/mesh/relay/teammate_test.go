package relay

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/tsauth"
)

func TestTeammateFenceAllowsSessionsAndInboxWhileDenyingMailboxAndStaticExcluded(t *testing.T) {
	dir := t.TempDir()
	tsULA := func(suf string) string {
		return strings.Join([]string{"fd7a", "115c", "a1e0", "", suf}, ":")
	}
	ownerDev1IP := tsULA("41")
	ownerDev3WSLIP := tsULA("42")
	ownerDev2IP := tsULA("43")
	teammateWSLIP := tsULA("44")
	assocNodeIP := tsULA("45")
	strangerIP := tsULA("99")
	whois := func(_ context.Context, ip string) (tsauth.Identity, error) {
		switch ip {
		case ownerDev1IP:
			return tsauth.Identity{IP: ip, Node: "owner-wsl-1", FQDN: "owner-wsl-1.example.invalid", Tags: []string{"tag:agent-host", "tag:wsl"}, NodeID: 8944}, nil
		case ownerDev3WSLIP:
			return tsauth.Identity{IP: ip, Node: "owner-wsl-3", FQDN: "owner-wsl-3.example.invalid", Tags: []string{"tag:agent-host", "tag:wsl"}, NodeID: 8945}, nil
		case ownerDev2IP:
			return tsauth.Identity{IP: ip, Node: "owner-wsl-2", FQDN: "owner-wsl-2.example.invalid", Tags: []string{"tag:agent-host", "tag:wsl"}, NodeID: 8946}, nil
		case teammateWSLIP:
			return tsauth.Identity{IP: ip, Node: "teammate-wsl", FQDN: "teammate-wsl.example.invalid", Tags: []string{"tag:wsl"}, NodeID: 8947}, nil
		case assocNodeIP:
			return tsauth.Identity{IP: ip, Node: "assoc-box", FQDN: "assoc-box.example.invalid", NodeID: 8948}, nil
		case strangerIP:
			return tsauth.Identity{IP: ip, Node: "stranger-box", FQDN: "stranger-box.example.invalid", NodeID: 9999}, nil
		}
		return tsauth.Identity{IP: ip}, tsauth.ErrNotTailnet
	}
	cfg := Config{
		Host:        "studio-host",
		Hid:         "node-1",
		Listen:      "[" + tsULA("54") + "]:7420",
		AllowTags:   []string{"tag:agent-host"},
		ReplyDir:    filepath.Join(dir, "replies"),
		MailboxPath: filepath.Join(dir, "mb", "mailbox.jsonl"),
	}
	r, err := New(cfg, whois, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.mailbox.close()
	if len(r.cfg.TeammateTags) != 1 || r.cfg.TeammateTags[0] != "tag:wsl" {
		t.Fatalf("default TeammateTags = %v, want [tag:wsl]", r.cfg.TeammateTags)
	}
	if len(r.cfg.TeammateNodes) != 0 {
		t.Fatalf("default TeammateNodes = %v, want []", r.cfg.TeammateNodes)
	}
	r.disc = func(context.Context) (discover.Report, []discover.Local) {
		now := time.Now()
		loc := discover.Local{
			Session: discover.Session{SessionID: "sess-1", Name: "coord", Tool: discover.ToolAgy, Inbox: discover.InboxNone, Inbound: discover.InboundAccept, MailboxEnabled: true, SeenAt: now},
		}
		return discover.Report{Schema: discover.Schema, Host: "studio-host", ObservedAt: now, Sessions: []discover.Session{loc.Session}}, []discover.Local{loc}
	}
	r.Rescan(context.Background())
	h := r.Handler()

	// Configured teammate node or non-studio tag:wsl node hits teammate capability fence.
	cfgFence := cfg
	cfgFence.TeammateNodes = []string{"assoc-box"}
	cfgFence.MailboxPath = filepath.Join(dir, "mb-fence", "mailbox.jsonl")
	rFence, err := New(cfgFence, whois, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rFence.mailbox.close()
	rFence.disc = r.disc
	rFence.Rescan(context.Background())
	hFence := rFence.Handler()

	teammates := []struct {
		node string
		addr string
	}{
		{"teammate-wsl", "[" + teammateWSLIP + "]:55000"},
		{"assoc-box", "[" + assocNodeIP + "]:55000"},
	}
	for _, tm := range teammates {
		reqSess := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
		reqSess.RemoteAddr = tm.addr
		wSess := httptest.NewRecorder()
		hFence.ServeHTTP(wSess, reqSess)
		if wSess.Code != http.StatusOK {
			t.Fatalf("GET /v1/sessions from %s: %d %s", tm.node, wSess.Code, wSess.Body.String())
		}

		reqInbox := httptest.NewRequest(http.MethodPost, "/v1/inbox/sess-1", bytes.NewBufferString(`{"from_host":"`+tm.node+`","from_session":"d729c2a2","from_name":"assoc-agent","body":"ping-`+tm.node+`"}`))
		reqInbox.RemoteAddr = tm.addr
		wInbox := httptest.NewRecorder()
		hFence.ServeHTTP(wInbox, reqInbox)
		if wInbox.Code != http.StatusAccepted {
			t.Fatalf("POST /v1/inbox/sess-1 from %s: %d %s", tm.node, wInbox.Code, wInbox.Body.String())
		}

		reqSpoof := httptest.NewRequest(http.MethodPost, "/v1/inbox/sess-1", bytes.NewBufferString(`{"from_host":"studio-host","from_session":"d729c2a2","from_name":"spoof","body":"ping"}`))
		reqSpoof.RemoteAddr = tm.addr
		wSpoof := httptest.NewRecorder()
		hFence.ServeHTTP(wSpoof, reqSpoof)
		if wSpoof.Code != http.StatusForbidden {
			t.Fatalf("spoofed from_host from %s: %d %s, want 403", tm.node, wSpoof.Code, wSpoof.Body.String())
		}

		for _, mbReq := range []*http.Request{
			httptest.NewRequest(http.MethodGet, "/v1/mailbox/sess-1", nil),
			httptest.NewRequest(http.MethodPost, "/v1/mailbox/sess-1/ack", bytes.NewBufferString(`{}`)),
		} {
			mbReq.RemoteAddr = tm.addr
			wMb := httptest.NewRecorder()
			hFence.ServeHTTP(wMb, mbReq)
			if wMb.Code != http.StatusForbidden {
				t.Fatalf("%s %s from %s: %d %s, want 403", mbReq.Method, mbReq.URL.Path, tm.node, wMb.Code, wMb.Body.String())
			}
		}
	}

	// Promoted owner WSL hosts are NOT fenced on own mailbox even if still tagged tag:wsl.
	for _, selfOwner := range []struct {
		host string
		addr string
	}{
		{"owner-wsl-1", "[" + ownerDev1IP + "]:55000"},
		{"owner-wsl-3", "[" + ownerDev3WSLIP + "]:55000"},
		{"owner-wsl-2", "[" + ownerDev2IP + "]:55000"},
	} {
		selfCfg := Config{
			Host:        selfOwner.host,
			Hid:         selfOwner.host,
			Listen:      "[" + tsULA("60") + "]:7420",
			AllowTags:   []string{"tag:agent-host"},
			ReplyDir:    filepath.Join(dir, "replies-"+selfOwner.host),
			MailboxPath: filepath.Join(dir, "mb-"+selfOwner.host, "mailbox.jsonl"),
		}
		rSelf, err := New(selfCfg, whois, nil)
		if err != nil {
			t.Fatal(err)
		}
		rSelf.locals = append(rSelf.locals, discover.Local{Session: discover.Session{SessionID: "sess-1", Tool: "claude", MailboxEnabled: true, Inbox: discover.InboxNone}})
		mbReq := httptest.NewRequest(http.MethodGet, "/v1/mailbox/sess-1", nil)
		mbReq.RemoteAddr = selfOwner.addr
		wSelf := httptest.NewRecorder()
		rSelf.Handler().ServeHTTP(wSelf, mbReq)
		rSelf.mailbox.close()
		if wSelf.Code != http.StatusOK {
			t.Fatalf("promoted owner %s self mailbox got %d %s, want 200", selfOwner.host, wSelf.Code, wSelf.Body.String())
		}
	}

	reqStranger := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
	reqStranger.RemoteAddr = "[" + strangerIP + "]:55000"
	wStranger := httptest.NewRecorder()
	h.ServeHTTP(wStranger, reqStranger)
	if wStranger.Code != http.StatusForbidden {
		t.Fatalf("GET /v1/sessions from stranger-box: %d %s, want 403", wStranger.Code, wStranger.Body.String())
	}
}

func TestPeerMailAllowedResolvesAssociateWhileKeepingStaticM02Blocked(t *testing.T) {
	tsULA := func(suf string) string {
		return strings.Join([]string{"fd7a", "115c", "a1e0", "", suf}, ":")
	}
	ownerDev1IP := tsULA("41")
	ownerDev3IP := tsULA("42")
	homeIP := tsULA("77")
	corpIP := tsULA("88")
	dirJSON := `{"schema":"fleet.hosts.v1","hosts":[
		{"excluded":true,"excluded_code":"third-party-shared","excluded_reason":"excluded: owner_class third-party-shared","peer_mail_allowed":true,"hid":"owner-dev-1","registry_name":"owner-wsl-1","tailnet_ip":"` + ownerDev1IP + `"},
		{"excluded":true,"excluded_code":"third-party-shared","excluded_reason":"excluded: owner_class third-party-shared","peer_mail_allowed":false,"hid":"owner-dev-3","registry_name":"owner-wsl-3","aliases":["owner-host-3"],"tailnet_ip":"` + ownerDev3IP + `"},
		{"excluded":true,"excluded_code":"compiled-in","excluded_reason":"excluded: home-pc (excluded host)","peer_mail_allowed":true,"hid":"home-pc","registry_name":"home-pc","tailnet_ip":"` + homeIP + `"},
		{"excluded":true,"excluded_code":"employer-managed","excluded_reason":"excluded: owner_class employer-managed","peer_mail_allowed":true,"hid":"corp","registry_name":"corp-box","tailnet_ip":"` + corpIP + `"}
	]}`
	wantOwner1 := "[" + ownerDev1IP + "]:7420"
	wantOwner3 := "[" + ownerDev3IP + "]:7420"
	d := newDirServer(t, dirJSON)
	p, _ := resolverFor(t, d, map[string]string{"owner-wsl-1": wantOwner1})
	addr, _, err := p.Resolve(context.Background(), "owner-dev-1")
	if err != nil || addr != wantOwner1 {
		t.Fatalf("Resolve(owner-dev-1) = %q %v, want %s", addr, err, wantOwner1)
	}
	addrStatic, _, err := p.Resolve(context.Background(), "owner-wsl-1")
	if err != nil || addrStatic != wantOwner1 {
		t.Fatalf("Resolve(owner-wsl-1) after cache warm = %q %v, want %s", addrStatic, err, wantOwner1)
	}
	for _, blocked := range []string{"owner-dev-3", "owner-wsl-3", "owner-host-3", "home-pc", "corp-box"} {
		if _, _, err := p.Resolve(context.Background(), blocked); !errors.Is(err, ErrExcludedHost) || !strings.Contains(err.Error(), "excluded") {
			t.Fatalf("Resolve(%q) = %v, want ErrExcludedHost", blocked, err)
		}
	}

	ownerDev3EnabledJSON := `{"schema":"fleet.hosts.v1","hosts":[
		{"excluded":true,"excluded_code":"third-party-shared","excluded_reason":"excluded: owner_class third-party-shared","peer_mail_allowed":true,"hid":"owner-dev-3","registry_name":"owner-wsl-3","aliases":["owner-host-3"],"tailnet_ip":"` + ownerDev3IP + `"}
	]}`
	dEnabled := newDirServer(t, ownerDev3EnabledJSON)
	pEnabled, _ := resolverFor(t, dEnabled, nil)
	for _, name := range []string{"owner-dev-3", "owner-wsl-3", "owner-host-3"} {
		got, _, err := pEnabled.Resolve(context.Background(), name)
		if err != nil || got != wantOwner3 {
			t.Fatalf("Resolve(%q) = %q %v, want %s", name, got, err, wantOwner3)
		}
	}
}
