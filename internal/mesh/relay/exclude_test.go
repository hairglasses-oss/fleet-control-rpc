package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The directory names the excluded hosts the way the controller would: by hid,
// registry_name or only by MagicDNS label (studio-host-6 is workstation-beta).
const excludedHosts = `{"schema":"fleet.hosts.v1","hosts":[
 {"excluded":false,"hid":"node-2","registry_name":"studio-host-2","magicdns":"studio-host-2.example.invalid","tailnet_ip":"fd7a:115c:a1e0::69"},
 {"excluded":true,"excluded_reason":"excluded: workstation-beta (excluded host)","hid":"node-6","registry_name":"studio-host-6","magicdns":"workstation-beta.example.invalid","tailnet_ip":"fd7a:115c:a1e0::108"},
 {"excluded":true,"excluded_reason":"excluded: laptop-1","hid":"laptop-1","registry_name":"workstation-laptop-1","tailnet_ip":"fd7a:115c:a1e0::5"},
 {"excluded":true,"excluded_reason":"excluded: restricted-org-box (restricted-organisation host)","hid":"node-8","registry_name":"restricted-org-box","tailnet_ip":"fd7a:115c:a1e0::86"}]}`

// Rows the compiled-in rules do not name: only the controller's registry verdict
// (or its absence) decides them.
const registryVerdictHosts = `{"schema":"fleet.hosts.v1","hosts":[
 {"excluded":true,"excluded_reason":"excluded: partner-box (owner_class teammate)","hid":"node-9","registry_name":"partner-box","tailnet_ip":"fd7a:115c:a1e0::9"},
 {"excluded":true,"hid":"node-10","registry_name":"quiet-box","tailnet_ip":"fd7a:115c:a1e0::10"},
 {"hid":"node-3","registry_name":"studio-host-3","tailnet_ip":"fd7a:115c:a1e0::3"},
 {"excluded":false,"hid":"node-4","registry_name":"studio-host-4","tailnet_ip":"fd7a:115c:a1e0::4"}]}`

func TestRegistryVerdictFromController(t *testing.T) {
	d := newDirServer(t, registryVerdictHosts)
	p, _ := resolverFor(t, d, nil)
	cases := []struct{ name, why string }{
		{"node-9", "excluded: partner-box (owner_class teammate)"},      // registry-only exclusion, by hid
		{"partner-box", "excluded: partner-box (owner_class teammate)"}, // same row by registry_name
		{"quiet-box", "excluded by the controller registry (no reason given)"},
		{"node-3", `has no excluded field`},        // an older controller: fail closed
		{"studio-host-3", `has no excluded field`}, // same row by registry_name
	}
	for _, c := range cases {
		if _, _, err := p.Resolve(context.Background(), c.name); !errors.Is(err, ErrExcludedHost) || !strings.Contains(err.Error(), c.why) {
			t.Errorf("Resolve(%q) err = %v, want ErrExcludedHost with %q", c.name, err, c.why)
		}
		if _, _, err := p.Canonical(context.Background(), c.name); !errors.Is(err, ErrExcludedHost) || !strings.Contains(err.Error(), c.why) {
			t.Errorf("Canonical(%q) err = %v, want ErrExcludedHost with %q", c.name, err, c.why)
		}
	}
	// control: excluded:false resolves through the directory
	if addr, _, err := p.Resolve(context.Background(), "node-4"); err != nil || addr != "[fd7a:115c:a1e0::4]:7420" {
		t.Fatalf("node-4 -> %q %v", addr, err)
	}
	if c, _, err := p.Canonical(context.Background(), "node-4"); err != nil || c != "studio-host-4" {
		t.Fatalf("Canonical(node-4) -> %q %v", c, err)
	}
}

// A config peers entry never bypasses placement-exclusion, but it must not gain a controller
// dependency either: the static path consults only a directory answer the
// resolver already holds (no fetch), and refuses only on an explicit
// excluded:true there. No cached answer, or a row without the field, keeps the
// configured address.
func TestConfigPeerHonorsCachedRegistryVerdict(t *testing.T) {
	d := newDirServer(t, registryVerdictHosts)
	peers := map[string]string{"partner-box": "198.51.100.9:7420", "studio-host-3": "198.51.100.3:7420"}
	p, _ := resolverFor(t, d, peers)

	// nothing cached yet: the static path asks nobody and answers from config
	before := d.gets.Load()
	if addr, src, err := p.Resolve(context.Background(), "partner-box"); err != nil || addr != "198.51.100.9:7420" || src != SourceStatic {
		t.Fatalf("partner-box before any directory fetch -> %q %s %v", addr, src, err)
	}
	if got := d.gets.Load(); got != before {
		t.Fatalf("static path asked the controller %d times", got-before)
	}

	// warm the cache through a directory lookup, then the cached verdict applies
	if _, _, err := p.Resolve(context.Background(), "node-4"); err != nil {
		t.Fatalf("node-4: %v", err)
	}
	for _, call := range []string{"Resolve", "Canonical"} {
		var err error
		if call == "Resolve" {
			_, _, err = p.Resolve(context.Background(), "partner-box")
		} else {
			_, _, err = p.Canonical(context.Background(), "partner-box")
		}
		if !errors.Is(err, ErrExcludedHost) || !strings.Contains(err.Error(), "owner_class teammate") {
			t.Errorf("%s(partner-box) with cached excluded:true -> %v, want ErrExcludedHost", call, err)
		}
	}
	// a cached row without the field does not cut off a configured peer
	if addr, src, err := p.Resolve(context.Background(), "studio-host-3"); err != nil || addr != "198.51.100.3:7420" || src != SourceStatic {
		t.Fatalf("studio-host-3 -> %q %s %v, want the config peers entry", addr, src, err)
	}
}

func TestResolveRefusesM02ExcludedPeers(t *testing.T) {
	d := newDirServer(t, excludedHosts)
	p, _ := resolverFor(t, d, map[string]string{"laptop-2": "[fd7a:115c:a1e0::9]:7420", "studio-host-2": "[fd7a:115c:a1e0::69]:7420"})
	cases := []struct{ name, why string }{
		{"laptop-2", "excluded: laptop-2"},              // a config peers entry never bypasses placement-exclusion
		{"home-pc", "excluded: home-pc"},                // refused by name, before any lookup
		{"node-6", "excluded: workstation-beta"},        // known only by its MagicDNS label
		{"studio-host-6", "excluded: workstation-beta"}, // same host by registry_name
		{"laptop-1", "excluded: laptop-1"},              // by hid
		{"restricted-org-box", "excluded: restricted-org-box (restricted-organisation host)"},
		{"node-8", "excluded: restricted-org-box (restricted-organisation host)"},
	}
	for _, c := range cases {
		for _, call := range []string{"Resolve", "Canonical"} {
			var err error
			if call == "Resolve" {
				_, _, err = p.Resolve(context.Background(), c.name)
			} else {
				_, _, err = p.Canonical(context.Background(), c.name)
			}
			if !errors.Is(err, ErrExcludedHost) || !strings.Contains(err.Error(), c.why) {
				t.Errorf("%s(%q) err = %v, want ErrExcludedHost with %q", call, c.name, err, c.why)
			}
		}
	}
	// control: a fleet host still resolves through both config peers and the directory
	if addr, _, err := p.Resolve(context.Background(), "studio-host-2"); err != nil || addr != "[fd7a:115c:a1e0::69]:7420" {
		t.Fatalf("studio-host-2 -> %q %v", addr, err)
	}
	if addr, _, err := p.Resolve(context.Background(), "node-2"); err != nil || addr != "[fd7a:115c:a1e0::69]:7420" {
		t.Fatalf("node-2 -> %q %v", addr, err)
	}
}

func TestExcludedNameRefusedWithoutAskingController(t *testing.T) {
	d := newDirServer(t, excludedHosts)
	p, _ := resolverFor(t, d, nil)
	before := d.gets.Load()
	if _, _, err := p.Resolve(context.Background(), "laptop-1"); !errors.Is(err, ErrExcludedHost) {
		t.Fatalf("laptop-1 err = %v", err)
	}
	if got := d.gets.Load(); got != before {
		t.Fatalf("controller asked %d times for a name placement-exclusion refuses outright", got-before)
	}
}

func TestForwardRefusesExcludedPeerBeforePosting(t *testing.T) {
	r := &Relay{peers: NewPeerResolver(Config{Host: "studio-host", Listen: "192.0.2.10:7420", Peers: map[string]string{"home-pc": "198.51.100.7:7420"}}, nil)}
	if _, code, err := r.Forward(context.Background(), "home-pc", "sid", Inbound{}); !errors.Is(err, ErrExcludedHost) || code != 0 {
		t.Fatalf("Forward to home-pc: code=%d err=%v, want no POST and ErrExcludedHost", code, err)
	}
}

// A placement-exclusion refusal on the relay's own forward path (replies) is logged under the
// deliver event with verdict=refused_excluded, so Loki's
// {job="fleet-mesh"} | json | event="deliver" query shows it.
func TestForwardLogsRefusedExcluded(t *testing.T) {
	var buf bytes.Buffer
	r := &Relay{
		cfg:   Config{Host: "studio-host"},
		log:   slog.New(slog.NewJSONHandler(&buf, nil)),
		peers: NewPeerResolver(Config{Host: "studio-host", Listen: "192.0.2.10:7420"}, nil),
	}
	if _, _, err := r.Forward(context.Background(), "laptop-2", "sid-1", Inbound{FromSession: "me"}); !errors.Is(err, ErrExcludedHost) {
		t.Fatalf("Forward to laptop-2: %v", err)
	}
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("log line %q: %v", buf.String(), err)
	}
	for k, want := range map[string]string{"event": "deliver", "verdict": "refused_excluded", "to_host": "laptop-2", "to_session": "sid-1", "from_host": "studio-host", "from_session": "me"} {
		if rec[k] != want {
			t.Errorf("log %s = %v, want %q (line %s)", k, rec[k], want, buf.String())
		}
	}
}

func TestAssociateHostFencingAndOfflineOutbox(t *testing.T) {
	for _, fenced := range []string{"assoc-consented-wsl", "assoc-observe-wsl", "fenced-host", "fenced-host-1", "home-pc", "finance-pc", "finance-pc-1", "restricted-u1-dev", "restricted-u2-air", "node-7", "node-8", "restricted-org-box"} {
		if err := CheckProbeExcluded(fenced, fenced); !errors.Is(err, ErrExcludedHost) {
			t.Fatalf("CheckProbeExcluded(%q) = %v, want ErrExcludedHost", fenced, err)
		}
	}
	for _, studio := range []string{"node-1", "studio-host", "node-2", "studio-host-2", "node-3", "node-4", "node-5", "workstation-alpha", "node-6", "studio-host-6", "node-10", "studio-host-10", "owner-host-2", "owner-wsl-2", "owner-dev-2", "owner-dev-1", "owner-wsl-1", "owner-dev-3", "owner-wsl-3", "owner-host-3"} {
		if err := CheckProbeExcluded(studio, studio); err != nil {
			t.Fatalf("CheckProbeExcluded(%q) = %v, want nil", studio, err)
		}
	}
	if !SameFleetHost("node-10", "studio-host-10") || !SameFleetHost("studio-host-10", "node-10") {
		t.Fatalf("expected SameFleetHost to match node-10 and studio-host-10")
	}

	httpHits := 0
	trapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		httpHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer trapSrv.Close()
	trapAddr := strings.TrimPrefix(trapSrv.URL, "http://")

	liveHits := map[string]int{}
	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in Inbound
		if err := json.NewDecoder(req.Body).Decode(&in); err == nil {
			liveHits[in.FromSession+":"+req.URL.Path]++
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"schema":"fleet-mesh.inbox.v1","verdict":"ACCEPTED","message_id":"msg-1"}`))
	}))
	defer liveSrv.Close()
	liveAddr := strings.TrimPrefix(liveSrv.URL, "http://")

	outboxDir := filepath.Join(t.TempDir(), "associate-outbox")
	r := &Relay{
		cfg:       Config{Host: "studio-host-2"},
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		client:    liveSrv.Client(),
		outboxDir: outboxDir,
		peers: NewPeerResolver(Config{
			Host:   "studio-host-2",
			Listen: "198.51.100.2:7420",
			Peers: map[string]string{
				"owner-wsl-2":         liveAddr,
				"owner-wsl-1":         liveAddr,
				"owner-wsl-3":         liveAddr,
				"assoc-consented-wsl": trapAddr,
				"assoc-observe-wsl":   trapAddr,
				"fenced-host-1":       trapAddr,
				"home-pc":             trapAddr,
				"finance-pc-1":        trapAddr,
				"restricted-org-box":  trapAddr,
			},
		}, nil),
	}

	for _, owner := range []string{"owner-wsl-2", "owner-wsl-1", "owner-wsl-3"} {
		res, code, err := r.Forward(context.Background(), owner, "inbox", Inbound{FromHost: "studio-host-2", FromSession: "coord-1", FromName: "coord", Body: "hello " + owner})
		if err != nil || code != 202 || res.Verdict != "ACCEPTED" {
			t.Fatalf("Forward(%s): code=%d res=%+v err=%v", owner, code, res, err)
		}
	}
	if liveHits["coord-1:/v1/inbox/inbox"] != 3 {
		t.Fatalf("expected 3 live HTTP forwards to promoted owner hosts, got %v", liveHits)
	}

	outRes, outCode, outErr := r.Forward(context.Background(), "assoc-consented-wsl", "inbox", Inbound{FromHost: "studio-host-2", FromSession: "coord-1", FromName: "coord", Body: "hello assoc"})
	if outErr != nil || outCode != 202 || outRes.Verdict != "ACCEPTED" || httpHits != 0 {
		t.Fatalf("Forward(assoc-consented-wsl): code=%d res=%+v err=%v httpHits=%d", outCode, outRes, outErr, httpHits)
	}
	outFile := filepath.Join(outboxDir, "assoc-consented-wsl.json")
	st, err := os.Lstat(outFile)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 regular outbox file at %s, got st=%v err=%v", outFile, st, err)
	}
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["host"] != "assoc-consented-wsl" || doc["host_class"] != "consented_associate" || doc["auto_send"] != false || doc["message"] != "hello assoc" {
		t.Fatalf("unexpected outbox payload: %+v", doc)
	}

	for _, denied := range []string{"assoc-observe-wsl", "assoc-observe", "fenced-host-1", "home-pc", "finance-pc-1", "restricted-org-box", "restricted-u1-dev", "restricted-u2-air", "node-7", "node-8"} {
		if _, code, err := r.Forward(context.Background(), denied, "sid-1", Inbound{FromHost: "studio-host-2", FromSession: "coord-1", Body: "task"}); !errors.Is(err, ErrExcludedHost) || code != 0 {
			t.Fatalf("Forward(%q) = code %d err %v, want ErrExcludedHost and 0 dials", denied, code, err)
		}
	}
	if httpHits != 0 {
		t.Fatalf("expected 0 live HTTP dials to fenced hosts, got %d", httpHits)
	}
}

func TestSameFleetHostAliases(t *testing.T) {
	if !SameFleetHost("gcp-jumphost-example", "cloud-1") {
		t.Fatal("expected gcp-jumphost-example to match cloud-1")
	}
	if !SameFleetHost("studio-host-2", "node-2") {
		t.Fatal("expected studio-host-2 to match node-2")
	}
	if !SameFleetHost("workstation-alpha", "node-5") {
		t.Fatal("expected workstation-alpha to match node-5")
	}
	if SameFleetHost("gcp-jumphost-example", "node-2") {
		t.Fatal("expected cloud-1 hostname not to match node-2")
	}
	if SameFleetHost("", "cloud-1") {
		t.Fatal("expected empty host not to match cloud-1")
	}
}
