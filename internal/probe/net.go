package probe

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// fleetPeerPrefixes are the HostName prefixes that identify fleet peers.
// Hard-coded until the FCP registry supplies the peer list.
var fleetPeerPrefixes = []string{"studio-host", "workstation-alpha", "workstation-beta", "node-1", "node-2", "node-3", "node-4", "node-5", "node-6", "node-10"}

// lanPingLimitMs is the strict upper bound (exclusive) on the AVERAGE direct
// pong for net.lan. The standard's "under 2 ms" never held over tailscale0: the
// best same-LAN RTT measured over tailscale0 exceeded 2 ms, so lan is
// decided by a private underlay address and this bound only rejects a private
// address that is not actually near (a site-to-site VPN range, say).
const lanPingLimitMs = 10.0

// pingCount and the flags below are passed explicitly because the CLI defaults
// are --c 10 and --until-direct=true (stop at the first direct pong).
const pingCount = "5"

type tsPeer struct {
	HostName     string   `json:"HostName"`
	DNSName      string   `json:"DNSName"`
	TailscaleIPs []string `json:"TailscaleIPs"`
	Online       bool     `json:"Online"`
	Relay        string   `json:"Relay"`
	CurAddr      string   `json:"CurAddr"`
	PeerRelay    string   `json:"PeerRelay"`
}

type tsStatus struct {
	BackendState string            `json:"BackendState"`
	Self         tsPeer            `json:"Self"`
	Peer         map[string]tsPeer `json:"Peer"`
}

// pongRE matches the three documented pong forms:
//
//	pong from h (ip) via 192.0.2.5:41641 in 1ms            direct
//	pong from h (ip) via DERP(sfo) in 25ms                DERP relay
//	pong from h (ip) via peer-relay(1.2.3.4:7:vni:5) in 9ms   peer relay
var pongRE = regexp.MustCompile(`(?m)^pong from .*?\bvia (\S+) in ([0-9]+(?:\.[0-9]+)?)\s*(ms|µs|us|s)\b`)

type pong struct {
	via string // direct | derp | peer-relay
	ms  float64
}

func isFleetPeer(p tsPeer) bool {
	h := strings.ToLower(p.HostName)
	for _, pre := range fleetPeerPrefixes {
		if strings.HasPrefix(h, pre) {
			return true
		}
	}
	return false
}

func matchesPingPeer(p tsPeer, want string) bool {
	if p.HostName == want || strings.TrimSuffix(p.DNSName, ".") == strings.TrimSuffix(want, ".") {
		return true
	}
	for _, ip := range p.TailscaleIPs {
		if ip == want {
			return true
		}
	}
	return false
}

// privateCurAddr reports whether a direct path's underlay endpoint is a private
// address: RFC 1918, IPv6 ULA (fc00::/7) or link-local. Private-direct is a
// same-site signal, not an L2 guarantee.
func privateCurAddr(cur string) bool {
	if cur == "" {
		return false
	}
	host, _, err := net.SplitHostPort(cur)
	if err != nil {
		host = cur
	}
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	a = a.Unmap()
	return a.IsPrivate() || a.IsLinkLocalUnicast()
}

// parsePongs returns every pong line with its path kind and latency in ms.
func parsePongs(out []byte) []pong {
	var ps []pong
	for _, m := range pongRE.FindAllStringSubmatch(string(out), -1) {
		v, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			continue
		}
		switch m[3] {
		case "s":
			v *= 1000
		case "µs", "us":
			v /= 1000
		}
		via := "direct"
		switch {
		case strings.HasPrefix(m[1], "DERP("):
			via = "derp"
		case strings.HasPrefix(m[1], "peer-relay("):
			via = "peer-relay"
		}
		ps = append(ps, pong{via: via, ms: v})
	}
	return ps
}

// parsePongMs returns the largest latency in ms over all pong lines and the
// number of pong lines.
func parsePongMs(out []byte) (float64, int) {
	max, n := 0.0, 0
	for _, p := range parsePongs(out) {
		if p.ms > max {
			max = p.ms
		}
		n++
	}
	return max, n
}

func fmtMs(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// collectNet decides lan|direct|relay from `tailscale status --json` (path per
// fleet peer: CurAddr set means direct) and, for lan, a `tailscale ping`.
//
// The path (relay vs direct) is judged on the configured ping peer when one is
// set, else on every online fleet peer. lan needs a configured ping peer (no
// peer means no ping, so lan is never shown) and then a LAN target: the ping
// peer itself when its CurAddr is private, else the first online fleet peer by
// HostName whose CurAddr is private. The ping peer stays the iperf3 target
// either way, so a site whose ping peer is across the WAN keeps its WAN
// bandwidth sample while its label reflects the nearest peer. lan is shown
// when that target answers direct pongs averaging under lanPingLimitMs.
func collectNet(ctx context.Context, src Source, pingPeer string, facts map[string]string) Label {
	out, err := src.Run(ctx, "tailscale", "status", "--json")
	if err != nil {
		return unknown(AxisNet, "tailscale status --json failed: "+err.Error())
	}
	var st tsStatus
	if err := json.Unmarshal(out, &st); err != nil {
		return unknown(AxisNet, "tailscale status --json is not valid JSON: "+err.Error())
	}
	if st.BackendState != "Running" {
		return unknown(AxisNet, "tailscale backend state is "+strconv.Quote(st.BackendState)+", not Running")
	}
	if st.Self.Relay != "" {
		facts["net.self_relay_home"] = st.Self.Relay
	}

	var direct, relayed, undetermined, lanPeers []string
	considered := 0
	pingIsPrivate := false
	keys := make([]string, 0, len(st.Peer))
	for k := range st.Peer {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		p := st.Peer[k]
		if !p.Online || !isFleetPeer(p) {
			continue
		}
		if p.CurAddr != "" && privateCurAddr(p.CurAddr) {
			lanPeers = append(lanPeers, p.HostName)
		}
		if pingPeer != "" && !matchesPingPeer(p, pingPeer) {
			continue
		}
		considered++
		switch {
		case p.CurAddr != "":
			direct = append(direct, p.HostName)
			if pingPeer != "" && privateCurAddr(p.CurAddr) {
				pingIsPrivate = true
			}
		case p.Relay != "" || p.PeerRelay != "":
			kind := "derp:" + p.Relay
			if p.PeerRelay != "" {
				kind = "peer-relay:" + p.PeerRelay
			}
			relayed = append(relayed, p.HostName+"("+kind+")")
		default:
			undetermined = append(undetermined, p.HostName)
		}
	}
	sort.Strings(lanPeers)
	ev := map[string]string{
		"tailscale_status":   "tailscale status --json",
		"self_relay_home":    st.Self.Relay,
		"peers_considered":   strconv.Itoa(considered),
		"peers_direct":       strings.Join(direct, ","),
		"peers_relayed":      strings.Join(relayed, ","),
		"peers_undetermined": strings.Join(undetermined, ","),
		"lan_peers":          strings.Join(lanPeers, ","),
	}
	if pingPeer != "" {
		ev["ping_peer"] = pingPeer
	}
	if considered == 0 {
		return unknown(AxisNet, "no online fleet peer to measure a path")
	}
	facts["net.peers_direct"] = strconv.Itoa(len(direct))
	facts["net.peers_relayed"] = strconv.Itoa(len(relayed))
	facts["net.lan_peers"] = strings.Join(lanPeers, ",")
	if len(relayed) > 0 {
		return observed(AxisNet, "relay", "a fleet peer path is relayed (DERP or peer-relay)", ev)
	}
	if len(undetermined) > 0 {
		return unknown(AxisNet, "path undetermined (no CurAddr, no relay) for "+strings.Join(undetermined, ","))
	}

	// Every considered peer is direct. lan needs a private-direct target and an
	// active low-latency ping to it.
	if pingPeer == "" {
		return observed(AxisNet, "direct", "all online fleet peers have a direct path; no ping peer configured", ev)
	}
	target := ""
	switch {
	case pingIsPrivate:
		target = pingPeer
	case len(lanPeers) > 0:
		target = lanPeers[0]
	}
	if target == "" {
		return observed(AxisNet, "direct", "direct path; no fleet peer has a private underlay address so lan not shown", ev)
	}
	ev["lan_target"] = target
	facts["net.lan_target"] = target
	pout, perr := src.Run(ctx, "tailscale", "ping", "--c", pingCount, "--until-direct=false", "--timeout", "2s", target)
	if perr != nil {
		ev["ping"] = "failed: " + perr.Error()
		return observed(AxisNet, "direct", "direct path proven; tailscale ping failed so lan not shown", ev)
	}
	ps := parsePongs(pout)
	if len(ps) == 0 {
		ev["ping"] = "no pong lines"
		return observed(AxisNet, "direct", "direct path proven; tailscale ping returned no pong so lan not shown", ev)
	}
	maxMs, sum, nDirect, nRelayed := 0.0, 0.0, 0, 0
	for _, p := range ps {
		if p.ms > maxMs {
			maxMs = p.ms
		}
		if p.via != "direct" {
			nRelayed++
			continue
		}
		sum += p.ms
		nDirect++
	}
	ev["ping_ms_max"] = fmtMs(maxMs)
	ev["ping_pongs"] = strconv.Itoa(len(ps))
	ev["ping_direct_pongs"] = strconv.Itoa(nDirect)
	ev["ping_relayed_pongs"] = strconv.Itoa(nRelayed)
	facts["net.ping_ms_max"] = ev["ping_ms_max"]
	if nDirect == 0 {
		return observed(AxisNet, "direct", "every pong to the lan target came through a relay so lan not shown", ev)
	}
	avg := sum / float64(nDirect)
	ev["ping_ms_avg"] = fmtMs(avg)
	facts["net.ping_ms_avg"] = ev["ping_ms_avg"]
	if avg < lanPingLimitMs {
		return observed(AxisNet, "lan", "private direct path to "+target+" and direct pongs average under 10 ms", ev)
	}
	return observed(AxisNet, "direct", "private direct path to "+target+" but direct pongs average 10 ms or more", ev)
}
