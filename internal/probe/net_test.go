package probe

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func tsPeerJSON(host, ip, relay, cur, peerRelay string, online bool) string {
	on := "false"
	if online {
		on = "true"
	}
	return `"nodekey:` + host + `": {"HostName":"` + host + `","DNSName":"` + host + `.example.invalid.","TailscaleIPs":["` + ip +
		`"],"Online":` + on + `,"Relay":"` + relay + `","CurAddr":"` + cur + `","PeerRelay":"` + peerRelay + `"}`
}

func tsStatusJSON(backend string, peers ...string) string {
	return `{"BackendState":"` + backend + `","Self":{"HostName":"studio-host","Relay":"sfo"},"Peer":{` + strings.Join(peers, ",") + `}}`
}

func TestCollectNetNode1Fixture(t *testing.T) {
	facts := map[string]string{}
	l := collectNet(context.Background(), FixtureSource{Dir: filepath.Join("testdata", "host-node-1-like")}, "", facts)
	if l.State != StateObserved || l.Value != "direct" {
		t.Fatalf("got %+v", l)
	}
	if facts["net.self_relay_home"] != "sfo" || facts["net.peers_direct"] != "4" || facts["net.peers_relayed"] != "0" {
		t.Fatalf("facts %v", facts)
	}
}

func TestCollectNetFixtureDirs(t *testing.T) {
	tests := []struct {
		dir, ping, want, state string
	}{
		{"net-relay", "", "relay", StateObserved},
		{"net-relay", "workstation-alpha", "relay", StateObserved},
		{"net-relay", "studio-host-2", "direct", StateObserved}, // ping fixture absent => direct
		{"net-lan", "", "direct", StateObserved},
		{"net-lan", "workstation-alpha", "lan", StateObserved},
		{"net-lan", "198.51.100.119", "lan", StateObserved},
		{"net-lan", "workstation-alpha.example.invalid.", "lan", StateObserved},
		{"net-lan", "workstation-alpha.example.invalid", "lan", StateObserved}, // DNSName carries the trailing dot, the flag does not
		{"net-lan", "nobody", "", StateUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.dir+"/"+tc.ping, func(t *testing.T) {
			facts := map[string]string{}
			l := collectNet(context.Background(), FixtureSource{Dir: filepath.Join("testdata", tc.dir)}, tc.ping, facts)
			if l.State != tc.state || l.Value != tc.want {
				t.Fatalf("got %+v", l)
			}
		})
	}
}

func TestCollectNet(t *testing.T) {
	a2 := func(relay, cur, pr string, on bool) string {
		return tsPeerJSON("studio-host-2", "198.51.100.12", relay, cur, pr, on)
	}
	mesh := func(relay, cur, pr string, on bool) string {
		return tsPeerJSON("workstation-alpha", "198.51.100.13", relay, cur, pr, on)
	}
	pong := func(ms ...string) string {
		var b strings.Builder
		for _, m := range ms {
			b.WriteString("pong from workstation-alpha (198.51.100.13) via [fd00::5]:41641 in " + m + "\n")
		}
		return b.String()
	}
	derpPong := func(ms ...string) string {
		var b strings.Builder
		for _, m := range ms {
			b.WriteString("pong from workstation-alpha (198.51.100.13) via DERP(sfo) in " + m + "\n")
		}
		return b.String()
	}
	const lanAddr = "[fd00::5]:41641"
	tests := []struct {
		name     string
		status   string // empty => no status fixture
		statErr  bool
		ping     string
		pingErr  bool
		pingArg  string
		want     string
		state    string
		reasonIn string
	}{
		{name: "empty tree", state: StateUnknown, reasonIn: "tailscale status"},
		{name: "status fails", statErr: true, state: StateUnknown, reasonIn: "tailscale status"},
		{name: "malformed json", status: "{nope", state: StateUnknown, reasonIn: "not valid JSON"},
		{name: "backend stopped", status: tsStatusJSON("Stopped", a2("sfo", "1.2.3.4:5", "", true)), state: StateUnknown, reasonIn: "not Running"},
		{name: "backend missing", status: `{"Peer":{}}`, state: StateUnknown, reasonIn: "not Running"},
		{name: "no peers", status: tsStatusJSON("Running"), state: StateUnknown, reasonIn: "no online fleet peer"},
		{name: "only offline fleet peer", status: tsStatusJSON("Running", a2("sfo", "1.2.3.4:5", "", false)), state: StateUnknown, reasonIn: "no online fleet peer"},
		{name: "only non-fleet peer", status: tsStatusJSON("Running", tsPeerJSON("iphone", "198.51.100.99", "sfo", "", "", true)), state: StateUnknown, reasonIn: "no online fleet peer"},
		{name: "all direct", status: tsStatusJSON("Running", a2("sfo", "1.2.3.4:5", "", true), mesh("sfo", "5.6.7.8:9", "", true)), want: "direct", state: StateObserved},
		{name: "direct despite DERP home set", status: tsStatusJSON("Running", a2("sfo", "1.2.3.4:5", "ignored", true)), want: "direct", state: StateObserved},
		{name: "one derp relayed", status: tsStatusJSON("Running", a2("sfo", "1.2.3.4:5", "", true), mesh("sea", "", "", true)), want: "relay", state: StateObserved},
		{name: "peer relay", status: tsStatusJSON("Running", a2("", "", "relayhost", true)), want: "relay", state: StateObserved},
		{name: "offline relayed peer ignored", status: tsStatusJSON("Running", a2("sfo", "1.2.3.4:5", "", true), mesh("sea", "", "", false)), want: "direct", state: StateObserved},
		{name: "undetermined path", status: tsStatusJSON("Running", a2("", "", "", true)), state: StateUnknown, reasonIn: "undetermined"},
		{name: "undetermined plus relayed is relay", status: tsStatusJSON("Running", a2("", "", "", true), mesh("sea", "", "", true)), want: "relay", state: StateObserved},
		{name: "ping 1ms is lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("1ms", "0.8ms", "1ms"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "ping 3.4ms over tailscale0 is lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("3.4ms", "3.1ms"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "avg 9.99ms is lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("9.99ms"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "avg exactly 10ms not lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("10ms"), pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "one slow pong averaged in", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("1ms", "9ms", "1ms"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "slow average not lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("1ms", "40ms", "1ms"), pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "ping in seconds not lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("1s"), pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "ping microseconds is lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("500µs"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "public CurAddr never lan however fast", status: tsStatusJSON("Running", mesh("sfo", "5.6.7.8:9", "", true)), ping: pong("1ms"), pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "CGNAT CurAddr is not private", status: tsStatusJSON("Running", mesh("sfo", fmt.Sprintf("%d.%d.0.9:41641", 100, 64), "", true)), ping: pong("1ms"), pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "ULA CurAddr is lan", status: tsStatusJSON("Running", mesh("sfo", "[fd00::5]:41641", "", true)), ping: pong("1ms"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "global v6 CurAddr not lan", status: tsStatusJSON("Running", mesh("sfo", "[2001:db8::5]:41641", "", true)), ping: pong("1ms"), pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "only derp pongs not lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: derpPong("1ms", "1ms"), pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "derp pongs excluded from average", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: derpPong("80ms") + pong("2ms"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "ping failed still direct", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), pingErr: true, pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "ping no pong still direct", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: "no reply\n", pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "ping peer by ip", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("1ms"), pingArg: "198.51.100.13", want: "lan", state: StateObserved},
		{name: "ping peer by dns trailing dot", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("1ms"), pingArg: "workstation-alpha.example.invalid.", want: "lan", state: StateObserved},
		{name: "ping peer relayed is relay", status: tsStatusJSON("Running", mesh("sea", "", "", true)), ping: pong("1ms"), pingArg: "workstation-alpha", want: "relay", state: StateObserved},
		{name: "ping peer relayed is relay despite lan sibling", status: tsStatusJSON("Running", a2("sfo", "[fd00::2]:41641", "", true), mesh("sea", "", "", true)), ping: pong("1ms"), pingArg: "workstation-alpha", want: "relay", state: StateObserved},
		{name: "ping peer narrows ignoring relayed sibling", status: tsStatusJSON("Running", a2("sea", "", "", true), mesh("sfo", lanAddr, "", true)), ping: pong("1ms"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "wan ping peer with lan sibling is lan", status: tsStatusJSON("Running", a2("sfo", "[fd00::2]:41641", "", true), mesh("sfo", "5.6.7.8:9", "", true)), ping: pong("3ms"), pingArg: "workstation-alpha", want: "lan", state: StateObserved},
		{name: "wan ping peer with offline lan sibling is direct", status: tsStatusJSON("Running", a2("sfo", "[fd00::2]:41641", "", false), mesh("sfo", "5.6.7.8:9", "", true)), ping: pong("1ms"), pingArg: "workstation-alpha", want: "direct", state: StateObserved},
		{name: "ping peer unmatched", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), pingArg: "nobody", state: StateUnknown, reasonIn: "no online fleet peer"},
		{name: "no pingPeer never lan", status: tsStatusJSON("Running", mesh("sfo", lanAddr, "", true)), ping: pong("1ms"), want: "direct", state: StateObserved},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			switch {
			case tc.statErr:
				mustWrite(t, filepath.Join(dir, "cmd", "tailscale.status.err"), "")
			case tc.status != "":
				mustWrite(t, filepath.Join(dir, "cmd", "tailscale.status.out"), tc.status)
			}
			switch {
			case tc.pingErr:
				mustWrite(t, filepath.Join(dir, "cmd", "tailscale.ping.err"), "")
			case tc.ping != "":
				mustWrite(t, filepath.Join(dir, "cmd", "tailscale.ping.out"), tc.ping)
			}
			facts := map[string]string{}
			l := collectNet(context.Background(), FixtureSource{Dir: dir}, tc.pingArg, facts)
			if l.Axis != AxisNet || l.State != tc.state || l.Value != tc.want {
				t.Fatalf("got %+v", l)
			}
			if tc.state == StateUnknown {
				if !strings.Contains(l.Reason, tc.reasonIn) {
					t.Fatalf("reason %q lacks %q", l.Reason, tc.reasonIn)
				}
				if len(l.Evidence) != 0 && l.Value != "" {
					t.Fatalf("unknown carries value")
				}
			} else if l.Evidence["tailscale_status"] == "" {
				t.Fatalf("missing evidence: %+v", l.Evidence)
			}
		})
	}
}

func TestCollectNetEvidenceAndFacts(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "cmd", "tailscale.status.out"),
		tsStatusJSON("Running", tsPeerJSON("studio-host-2", "198.51.100.12", "sfo", "1.2.3.4:5", "", true), tsPeerJSON("workstation-alpha", "198.51.100.13", "sea", "", "", true)))
	facts := map[string]string{}
	l := collectNet(context.Background(), FixtureSource{Dir: dir}, "", facts)
	if l.Value != "relay" || !strings.Contains(l.Evidence["peers_relayed"], "workstation-alpha(derp:sea)") || l.Evidence["peers_direct"] != "studio-host-2" {
		t.Fatalf("evidence %+v", l.Evidence)
	}
	if facts["net.peers_direct"] != "1" || facts["net.peers_relayed"] != "1" || facts["net.self_relay_home"] != "sfo" {
		t.Fatalf("facts %v", facts)
	}
	if _, ok := facts["net.ping_ms_max"]; ok {
		t.Fatal("ping fact set without ping")
	}

	mustWrite(t, filepath.Join(dir, "cmd", "tailscale.status.out"), tsStatusJSON("Running", tsPeerJSON("workstation-alpha", "198.51.100.13", "sfo", "[fd00::1:5]:41641", "", true)))
	mustWrite(t, filepath.Join(dir, "cmd", "tailscale.ping.out"), "pong from workstation-alpha (198.51.100.13) via [fd00::1:5]:41641 in 1ms\npong from workstation-alpha (198.51.100.13) via DERP(sfo) in 30ms\npong from workstation-alpha (198.51.100.13) via [fd00::1:5]:41641 in 0.6ms\n")
	facts = map[string]string{}
	l = collectNet(context.Background(), FixtureSource{Dir: dir}, "workstation-alpha", facts)
	if l.Value != "lan" || facts["net.ping_ms_max"] != "30" || l.Evidence["ping_ms_max"] != "30" ||
		facts["net.ping_ms_avg"] != "0.8" || l.Evidence["ping_direct_pongs"] != "2" || l.Evidence["ping_relayed_pongs"] != "1" ||
		facts["net.lan_target"] != "workstation-alpha" || facts["net.lan_peers"] != "workstation-alpha" {
		t.Fatalf("got %+v facts %v", l, facts)
	}
}

// TestCollectNetFleetPrefixIsAnchored: a peer whose HostName merely CONTAINS a
// fleet prefix is not a fleet peer, so its relayed path cannot force net=relay.
func TestCollectNetFleetPrefixIsAnchored(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, dir+"/cmd/tailscale.status.out", tsStatusJSON("Running",
		tsPeerJSON("studio-host-2", "198.51.100.12", "", "[fd00::2]:41641", "", true),
		tsPeerJSON("studio-host-5", "198.51.100.15", "", "[fd00::50:135]:41641", "", true),
		tsPeerJSON("studio-host-6", "100.1.1.6", "", "[fd00::50:199]:41641", "", true),
		tsPeerJSON("studio-host-10", "198.51.100.49", "", "[fd00::50:169]:41641", "", true),
		tsPeerJSON("node-3", "198.51.100.13", "", "[fd00::50:126]:41641", "", true),
		tsPeerJSON("node-10", "198.51.100.49", "", "[fd00::50:169]:41641", "", true),
		tsPeerJSON("owner-wsl-1", "198.51.100.41", "sfo", "", "", true),
		tsPeerJSON("owner-wsl-3", "198.51.100.51", "sfo", "", "", true),
		tsPeerJSON("xworkstation-alpha", "198.51.100.19", "sfo", "", "", true),
		tsPeerJSON("notstudio-host", "198.51.100.18", "", "", "nyc-pr", true),
	))
	facts := map[string]string{}
	l := collectNet(context.Background(), FixtureSource{Dir: dir}, "", facts)
	if l.State != StateObserved || l.Value != "direct" {
		t.Fatalf("contains-match must not count as fleet peer: %+v", l)
	}
	if l.Evidence["peers_considered"] != "6" || facts["net.peers_relayed"] != "0" {
		t.Fatalf("evidence %v facts %v", l.Evidence, facts)
	}
}

// TestCollectNetUnknownCarriesNoPeerFacts: with no fleet peer to measure, the
// label is unknown and no peer counts are published as facts (0/0 would read
// as a measurement).
func TestCollectNetUnknownCarriesNoPeerFacts(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, dir+"/cmd/tailscale.status.out", tsStatusJSON("Running",
		tsPeerJSON("studio-host-2", "198.51.100.12", "", "[fd00::2]:41641", "", false),
	))
	facts := map[string]string{}
	l := collectNet(context.Background(), FixtureSource{Dir: dir}, "", facts)
	if l.State != StateUnknown {
		t.Fatalf("got %+v", l)
	}
	if _, ok := facts["net.peers_direct"]; ok {
		t.Fatalf("unknown label must not publish peer counts: %v", facts)
	}
}

// TestCollectNetPingPeerByIP pins the TailscaleIPs match branch with a peer
// that is reachable only by IP (HostName and DNSName do not match the flag).
func TestCollectNetPingPeerByIP(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, dir+"/cmd/tailscale.status.out", tsStatusJSON("Running",
		tsPeerJSON("studio-host-2", "198.51.100.12", "", "[fd00::2]:41641", "", true),
		tsPeerJSON("workstation-alpha", "198.51.100.13", "sfo", "", "", true),
	))
	facts := map[string]string{}
	// select studio-host-2 by IP: workstation-alpha (relayed) must be excluded, so direct
	l := collectNet(context.Background(), FixtureSource{Dir: dir}, "198.51.100.12", facts)
	if l.State != StateObserved || l.Value != "direct" || l.Evidence["peers_considered"] != "1" {
		t.Fatalf("ip selection: %+v", l)
	}
	// an IP that matches nobody considers nothing
	l = collectNet(context.Background(), FixtureSource{Dir: dir}, "198.51.100.99", facts)
	if l.State != StateUnknown {
		t.Fatalf("unmatched ip: %+v", l)
	}
}

// TestCollectNetPingArgvAndTarget pins the ping flags (CLI defaults are --c 10
// and --until-direct=true) and that a WAN ping peer with a private-direct
// sibling pings the sibling: the node-2 site case, where every host pinged node-1
// across the WAN and so could never read lan.
func TestCollectNetPingArgvAndTarget(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, dir+"/cmd/tailscale.status.out", tsStatusJSON("Running",
		tsPeerJSON("studio-host", "198.51.100.11", "sfo", "203.0.113.91:41642", "", true),
		tsPeerJSON("studio-host-4", "198.51.100.14", "sfo", "[fd00::50:169]:41641", "", true),
		tsPeerJSON("studio-host-3", "198.51.100.13", "sfo", "[fd00::50:160]:41641", "", true),
	))
	mustWrite(t, dir+"/cmd/tailscale.ping.out", "pong from studio-host-3 (198.51.100.13) via [fd00::50:160]:41641 in 3ms\n")
	src := &recSource{FixtureSource: FixtureSource{Dir: dir}}
	facts := map[string]string{}
	l := collectNet(context.Background(), src, "studio-host", facts)
	if l.Value != "lan" || facts["net.lan_target"] != "studio-host-3" || facts["net.lan_peers"] != "studio-host-3,studio-host-4" {
		t.Fatalf("got %+v facts %v", l, facts)
	}
	want := "tailscale ping --c 5 --until-direct=false --timeout 2s studio-host-3"
	var got []string
	for _, c := range src.runs {
		if len(c) > 1 && c[1] == "ping" {
			got = append(got, strings.Join(c, " "))
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("ping argv %q, want [%q]", got, want)
	}
}

// TestPrivateCurAddr pins the private-underlay classification.
func TestPrivateCurAddr(t *testing.T) {
	for in, want := range map[string]bool{
		fmt.Sprintf("%d.0.0.5:41641", 10): true, fmt.Sprintf("%d.16.3.4:1", 172): true, "172.32.0.1:1": false, fmt.Sprintf("%d.16.50.79:41641", 172): true,
		"169.254.1.2:1": true, fmt.Sprintf("%d.%d.0.1:1", 100, 64): false, "203.0.113.91:41642": false,
		"[fd7a:115c::1]:41641": true, "[fe80::1]:1": true, "[2001:db8::1]:1": false,
		fmt.Sprintf("[::ffff:%d.0.0.1]:1", 10): true, "": false, "garbage": false, fmt.Sprintf("%d.0.0.5", 10): true,
	} {
		if got := privateCurAddr(in); got != want {
			t.Errorf("privateCurAddr(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestParsePongForms pins the three documented pong forms.
func TestParsePongForms(t *testing.T) {
	ps := parsePongs([]byte("pong from a (198.51.100.11) via [fd00::5]:41641 in 1ms\n" +
		"pong from a (198.51.100.11) via DERP(sfo) in 25ms\n" +
		"pong from a (198.51.100.11) via peer-relay(1.2.3.4:7777:vni:5) in 9ms\n" +
		"pong from a (198.51.100.11) via [fd00::1]:41641 in 700µs\n" +
		"timeout waiting for ping reply\n"))
	want := []pong{{"direct", 1}, {"derp", 25}, {"peer-relay", 9}, {"direct", 0.7}}
	if len(ps) != len(want) {
		t.Fatalf("got %+v", ps)
	}
	for i := range want {
		if ps[i] != want[i] {
			t.Fatalf("pong %d = %+v, want %+v", i, ps[i], want[i])
		}
	}
}
