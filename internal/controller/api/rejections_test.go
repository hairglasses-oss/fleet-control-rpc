package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/relayrev"
)

// TestRejectionCounterOnRefusedRun: a refused /v1/run (dry run included)
// counts each ineligible candidate once under its Cause, an unknown cause as
// "other", and /metrics exports every class of the closed vocabulary.
func TestRejectionCounterOnRefusedRun(t *testing.T) {
	r, _ := realStoreRig(t, &fakeLauncher{})
	r.placer.dec = model.Decision{At: t0, Reason: "no eligible host", Candidates: []model.Candidate{
		{Hid: "node-1", Reasons: []string{"unverified"}, Cause: "receipt"},
		{Hid: "laptop-1", Reasons: []string{"excluded: laptop-1"}, Cause: "excluded"},
		{Hid: "node-4", Reasons: []string{"odd"}, Cause: "bogus"},
	}}
	for i := 0; i < 2; i++ {
		if w := r.do("POST", "/v1/run", addrNode1, runReq(nil)); w.Code != http.StatusConflict {
			t.Fatalf("run %d: code %d %s", i, w.Code, w.Body.String())
		}
	}
	w := r.do("GET", "/metrics", addrNode2, nil)
	if w.Code != 200 {
		t.Fatalf("metrics %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`fleet_placement_rejections_total{reason_class="receipt"} 2`,
		`fleet_placement_rejections_total{reason_class="excluded"} 2`,
		`fleet_placement_rejections_total{reason_class="other"} 2`,
		`fleet_placement_rejections_total{reason_class="seats"} 0`,
		`fleet_placement_rejections_total{reason_class="lock"} 0`,
		"# TYPE fleet_placement_rejections_total counter",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(body, "bogus") || strings.Contains(body, `hid=`) {
		t.Errorf("metrics leaked an unbounded label:\n%s", body)
	}
}

// TestHostsReportExclusion: /v1/hosts carries the controller's placement-exclusion verdict on
// every row, including the registry-only alias rule the relay cannot see.
func TestHostsReportExclusion(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	r.srv.Exclude = exclusionWithAlias()
	r.store.snaps = []model.HostSnapshot{
		{Host: model.Host{Hid: "node-2", RegistryName: "studio-host-2", SSHAlias: "node-2", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "home-pc", RegistryName: "home-pc", SSHAlias: "home-pc", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "node-7", RegistryName: "node-7", SSHAlias: "node-7", Tag: model.TagAgentHost, State: model.HostActive}},
		{Host: model.Host{Hid: "studio-host-6", RegistryName: "studio-host-6", SSHAlias: "studio-host-6", Tag: model.TagAgentHost, State: model.HostActive}},
	}
	w := r.do("GET", "/v1/hosts", addrNode2, nil)
	if w.Code != 200 {
		t.Fatalf("hosts %d %s", w.Code, w.Body.String())
	}
	var doc struct {
		Hosts []map[string]any `json:"hosts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]any{}
	for _, h := range doc.Hosts {
		got[h["hid"].(string)] = h
	}
	for _, hid := range []string{"node-2", "studio-host-6"} {
		if ex, ok := got[hid]["excluded"]; !ok || ex != false {
			t.Errorf("%s excluded = %v (present %v); want false and present", hid, ex, ok)
		}
	}
	for _, hid := range []string{"home-pc", "node-7"} {
		h := got[hid]
		reason, _ := h["excluded_reason"].(string)
		if h["excluded"] != true || !strings.HasPrefix(reason, "excluded: ") {
			t.Errorf("%s excluded %v reason %q; want true with an excluded: reason", hid, h["excluded"], reason)
		}
	}
}

// exclusionWithAlias is a registry policy in which node-7 is excluded only through
// its registry alias laptop-1, which exclude.Static never sees. studio-host-6 keeps
// its alias workstation-beta and is not excluded (fleet-standard host).
func exclusionWithAlias() exclude.Policy {
	return exclude.FromRegistry([]model.RegistryHost{
		{Hid: "node-2", RegistryName: "studio-host-2", SSHAlias: "node-2", OwnerClass: "personal"},
		{Hid: "node-7", RegistryName: "node-7", SSHAlias: "node-7", Aliases: []string{"laptop-1"}, OwnerClass: "personal"},
		{Hid: "studio-host-6", RegistryName: "studio-host-6", SSHAlias: "studio-host-6", Aliases: []string{"workstation-beta"}, OwnerClass: "personal"},
		{Hid: "home-pc", RegistryName: "home-pc", SSHAlias: "home-pc", OwnerClass: "personal"},
	})
}

// TestRelayPollCounterOnMetrics: /metrics exports fleet_controller_relay_polls_total
// with HELP and TYPE, a series for every outcome (zero included) whose only
// label is outcome, and no host text.
func TestRelayPollCounterOnMetrics(t *testing.T) {
	r, _ := realStoreRig(t, &fakeLauncher{})
	polls := &relayrev.Counter{}
	for _, o := range []string{"ok", "ok", relayrev.ReasonNoAddress, "http_503", "node-1.example.invalid"} {
		polls.Add(o)
	}
	r.srv.RelayPolls = polls
	w := r.do("GET", "/metrics", addrNode2, nil)
	if w.Code != 200 {
		t.Fatalf("metrics %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"# HELP fleet_controller_relay_polls_total ",
		"# TYPE fleet_controller_relay_polls_total counter",
		`fleet_controller_relay_polls_total{outcome="ok"} 2`,
		`fleet_controller_relay_polls_total{outcome="no_address"} 1`,
		`fleet_controller_relay_polls_total{outcome="other"} 2`,
		`fleet_controller_relay_polls_total{outcome="timeout"} 0`,
		`fleet_controller_relay_polls_total{outcome="unreachable"} 0`,
		`fleet_controller_relay_polls_total{outcome="no_build_info"} 0`,
		`fleet_controller_relay_polls_total{outcome="bad_build_info"} 0`,
		`fleet_controller_relay_polls_total{outcome="read_error"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	series := 0
	for _, l := range strings.Split(body, "\n") {
		if !strings.HasPrefix(l, "fleet_controller_relay_polls_total") {
			continue
		}
		series++
		if !strings.HasPrefix(l, `fleet_controller_relay_polls_total{outcome="`) || strings.Count(l, "=") != 1 {
			t.Errorf("series with a label other than outcome: %q", l)
		}
	}
	if series != 8 {
		t.Errorf("%d series, want 8", series)
	}
	if strings.Contains(body, "node-1.example") || strings.Contains(body, "http_503") {
		t.Errorf("metrics leaked remote text:\n%s", body)
	}
	// Unwired: every outcome still emitted at 0.
	r.srv.RelayPolls = nil
	if b := r.do("GET", "/metrics", addrNode2, nil).Body.String(); !strings.Contains(b, `fleet_controller_relay_polls_total{outcome="ok"} 0`) {
		t.Errorf("unwired /metrics lacks the zero series")
	}
}
