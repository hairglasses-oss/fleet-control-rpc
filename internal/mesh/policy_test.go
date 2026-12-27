package mesh

import (
	"strings"
	"testing"
)

func TestStudioHostsPermitAllStandardMeshActions(t *testing.T) {
	studioHosts := []struct {
		input string
		canon string
	}{
		{"node-1", "node-1"},
		{"studio-host", "node-1"},
		{"studio-host-1", "node-1"},
		{"node-2", "node-2"},
		{"studio-host-2", "node-2"},
		{"node-3", "node-3"},
		{"studio-host-3", "node-3"},
		{"node-4", "node-4"},
		{"studio-host-4", "node-4"},
		{"node-5", "node-5"},
		{"studio-host-5", "node-5"},
		{"workstation-alpha", "node-5"},
		{"node-6", "node-6"},
		{"studio-host-6", "node-6"},
		{"workstation-beta", "node-6"},
		{"node-10", "node-10"},
		{"studio-host-10", "node-10"},
		{"owner-dev-2", "owner-wsl-2"},
		{"owner-host-2", "owner-wsl-2"},
		{"owner-wsl-2", "owner-wsl-2"},
		{"owner-dev-1", "owner-wsl-1"},
		{"owner-wsl-1", "owner-wsl-1"},
		{"owner-dev-3", "owner-wsl-3"},
		{"owner-wsl-3", "owner-wsl-3"},
		{"owner-host-3", "owner-wsl-3"},
	}
	for _, h := range studioHosts {
		if !IsStudioHost(h.input) || IsAssociateHost(h.input) {
			t.Fatalf("studio host %s role helper mismatch: studio=%v associate=%v", h.input, IsStudioHost(h.input), IsAssociateHost(h.input))
		}
		for _, act := range []string{ActionSend, ActionPeerMail, ActionFanout, ActionSpawn, ActionSSH, ActionObserve} {
			dec := EvaluatePolicy(RouteRequest{
				FromHost: "node-6",
				ToHost:   h.input + "/sess-1",
				Action:   act,
				AutoSend: true,
			})
			if !dec.Allowed || dec.Verdict != VerdictPermit || dec.CanonicalHost != h.canon || dec.Role != RoleStudio {
				t.Fatalf("studio host %s action %s unexpected decision: %+v", h.input, act, dec)
			}
			if !dec.PeerMailAllowed || !dec.LiveSSHAllowed || !dec.FanoutAllowed || !dec.EffectiveAutoSend {
				t.Fatalf("studio host %s capability flags wrong: %+v", h.input, dec)
			}
		}
		normReq, gotDec, err := EnforceRoutePolicy(RouteRequest{
			FromHost: "node-2",
			ToHost:   h.input + "/sess-1",
			Action:   ActionFanout,
			AutoSend: true,
		})
		if err != nil || normReq.ToHost != h.canon+"/sess-1" || gotDec.CanonicalHost != h.canon || gotDec.Role != RoleStudio {
			t.Fatalf("EnforceRoutePolicy(%s) = (%+v, %+v, %v), want to=%q canon=%q role=%q nil", h.input, normReq, gotDec, err, h.canon+"/sess-1", h.canon, RoleStudio)
		}
	}
}

func TestPromotedOwnerWSLHostsPermitOutboundAndBidirectionalStudioMesh(t *testing.T) {
	for _, from := range []string{"owner-wsl-2", "owner-wsl-1", "owner-wsl-3", "owner-host-3"} {
		for _, to := range []string{"node-1", "owner-host-2", "owner-dev-1", "owner-wsl-3"} {
			dec := EvaluatePolicy(RouteRequest{
				FromHost:  from,
				ToHost:    to + "/sess-1",
				Action:    ActionFanout,
				Transport: TransportSSH,
				AutoSend:  true,
			})
			if !dec.Allowed || dec.Verdict != VerdictPermit || dec.Role != RoleStudio || !dec.LiveSSHAllowed || !dec.FanoutAllowed || !dec.EffectiveAutoSend {
				t.Fatalf("%s -> %s must permit full studio route, got %+v", from, to, dec)
			}
		}
	}
}

func TestConsentedAssociateAllowsPeerMailWithAutoSendFalseAndRefusesAutoSendOrFanoutOrSSH(t *testing.T) {
	if IsStudioHost("assoc-consented-wsl") || !IsAssociateHost("assoc-consented-wsl") {
		t.Fatalf("assoc-consented-wsl role helper mismatch: studio=%v associate=%v", IsStudioHost("assoc-consented-wsl"), IsAssociateHost("assoc-consented-wsl"))
	}
	okDec := EvaluatePolicy(RouteRequest{
		FromHost:  "node-1",
		ToHost:    "assoc-consented-wsl/inbox",
		Action:    ActionPeerMail,
		Transport: TransportPeerMail,
		AutoSend:  false,
	})
	if !okDec.Allowed || okDec.Verdict != VerdictPermit || okDec.Role != RoleAssociateConsented || okDec.EffectiveAutoSend {
		t.Fatalf("assoc-consented-wsl peer-mail auto_send=false should permit, got %+v", okDec)
	}
	if !okDec.PeerMailAllowed || okDec.LiveSSHAllowed || okDec.FanoutAllowed {
		t.Fatalf("assoc-consented-wsl capability flags wrong: %+v", okDec)
	}

	autoSendDec := EvaluatePolicy(RouteRequest{
		FromHost:  "node-1",
		ToHost:    "assoc-consented-wsl/inbox",
		Action:    ActionSend,
		Transport: TransportPeerMail,
		AutoSend:  true,
	})
	if autoSendDec.Allowed || autoSendDec.Verdict != VerdictForbid || autoSendDec.ReasonCode != "associate_auto_send_forbidden" {
		t.Fatalf("assoc-consented-wsl auto_send=true must be forbidden, got %+v", autoSendDec)
	}

	for _, forbiddenAction := range []string{ActionFanout, ActionSpawn, ActionSSH} {
		dec := EvaluatePolicy(RouteRequest{
			FromHost: "node-1",
			ToHost:   "assoc-consented-wsl",
			Action:   forbiddenAction,
			AutoSend: false,
		})
		if dec.Allowed || dec.Verdict != VerdictForbid {
			t.Fatalf("assoc-consented-wsl action %s must be forbidden, got %+v", forbiddenAction, dec)
		}
	}

	sshTransportDec := EvaluatePolicy(RouteRequest{
		FromHost:  "node-1",
		ToHost:    "assoc-consented",
		Action:    ActionPeerMail,
		Transport: TransportSSH,
		AutoSend:  false,
	})
	if sshTransportDec.Allowed || sshTransportDec.ReasonCode != "associate_live_ssh_forbidden" {
		t.Fatalf("assoc-consented-wsl over ssh transport must be forbidden, got %+v", sshTransportDec)
	}

	normReq, obsDec, err := EnforceRoutePolicy(RouteRequest{
		FromHost: "node-1",
		ToHost:   "assoc-consented/inbox",
		Action:   ActionObserve,
		AutoSend: true,
	})
	if err != nil || normReq.ToHost != "assoc-consented-wsl/inbox" || normReq.AutoSend || !obsDec.Allowed {
		t.Fatalf("EnforceRoutePolicy observe on consented associate = (%+v, %+v, %v)", normReq, obsDec, err)
	}
}

func TestObserveOnlyAssociateRefusesSendFanoutSpawnAndSSH(t *testing.T) {
	if IsStudioHost("assoc-observe-wsl") || !IsAssociateHost("assoc-observe-wsl") {
		t.Fatalf("assoc-observe-wsl role helper mismatch: studio=%v associate=%v", IsStudioHost("assoc-observe-wsl"), IsAssociateHost("assoc-observe-wsl"))
	}
	obsDec := EvaluatePolicy(RouteRequest{
		FromHost: "node-6",
		ToHost:   "assoc-observe-wsl",
		Action:   ActionObserve,
		AutoSend: false,
	})
	if !obsDec.Allowed || obsDec.Verdict != VerdictPermit || obsDec.Role != RoleAssociateObserveOnly || obsDec.Transport != TransportOffline {
		t.Fatalf("assoc-observe-wsl observe should permit offline, got %+v", obsDec)
	}
	if obsDec.PeerMailAllowed || obsDec.LiveSSHAllowed || obsDec.FanoutAllowed {
		t.Fatalf("assoc-observe-wsl capability flags must all be false: %+v", obsDec)
	}

	for _, forbiddenAction := range []string{ActionSend, ActionPeerMail, ActionFanout, ActionSpawn, ActionSSH} {
		dec := EvaluatePolicy(RouteRequest{
			FromHost: "node-6",
			ToHost:   "assoc-observe-wsl/sess-1",
			Action:   forbiddenAction,
			AutoSend: false,
		})
		if dec.Allowed || dec.Verdict != VerdictForbid {
			t.Fatalf("assoc-observe-wsl action %s must be forbidden, got %+v", forbiddenAction, dec)
		}
	}

	outboundDec := EvaluatePolicy(RouteRequest{
		FromHost: "assoc-observe-wsl",
		ToHost:   "node-1/sess-1",
		Action:   ActionSend,
		AutoSend: false,
	})
	if outboundDec.Allowed || outboundDec.ReasonCode != "owner_dev_3_source_outbound_forbidden" {
		t.Fatalf("assoc-observe-wsl outbound must be forbidden, got %+v", outboundDec)
	}

	if _, _, err := EnforceRoutePolicy(RouteRequest{
		FromHost: "node-6",
		ToHost:   "assoc-observe-wsl/sess-1",
		Action:   ActionFanout,
	}); err == nil || !strings.Contains(err.Error(), "assoc-observe-wsl is observe-only") {
		t.Fatalf("expected EnforceRoutePolicy error for assoc-observe-wsl fanout, got %v", err)
	}
}

func TestExcludedAndUnknownHostsFailClosed(t *testing.T) {
	for _, host := range []string{"laptop-2", "laptop-1", "home-pc", "fenced-host-1", "finance-pc-1", "teammate-host-laptop", "node-7", "node-8", "restricted-u1-dev", "restricted-u2-air", "restricted-org-dev-1", "restricted-org-box", "mystery-box", "unknown", ""} {
		if IsStudioHost(host) || IsAssociateHost(host) {
			t.Fatalf("excluded/unknown host %q must not be classified as studio or associate", host)
		}
		dec := EvaluatePolicy(RouteRequest{
			FromHost: "node-1",
			ToHost:   host,
			Action:   ActionSend,
		})
		if dec.Allowed || dec.Verdict != VerdictForbid || strings.Contains(dec.Reason, "studio host") {
			t.Fatalf("host %q must fail closed as FORBID, got %+v", host, dec)
		}
	}
}
