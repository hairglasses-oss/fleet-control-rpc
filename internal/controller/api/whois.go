package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
)

// Node is the tailscale whois result for a request's source address.
type Node struct {
	Name string   // node hostname without the tailnet suffix, lower-case
	Tags []string // e.g. "tag:agent-host"
	IP   string
}

// HasTag reports whether the node carries the exact tag.
func (n Node) HasTag(tag string) bool {
	for _, t := range n.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// Whois resolves a request's remote address (host:port) to a tailnet node.
type Whois interface {
	Whois(ctx context.Context, remoteAddr string) (Node, error)
}

// StaticWhois is a Whois backed by a map keyed by the bare source ip. It is
// for tests and for a loopback dev mode.
type StaticWhois map[string]Node

// Whois implements Whois.
func (m StaticWhois) Whois(_ context.Context, remoteAddr string) (Node, error) {
	n, ok := m[hostOf(remoteAddr)]
	if !ok {
		return Node{}, errors.New("whois: no such node")
	}
	return n, nil
}

// ExecWhois runs `tailscale whois --json <ip>` through Runner.
type ExecWhois struct {
	Runner agent.Runner
}

// Whois implements Whois.
func (e ExecWhois) Whois(ctx context.Context, remoteAddr string) (Node, error) {
	if e.Runner == nil {
		return Node{}, errors.New("whois: no runner")
	}
	ip := hostOf(remoteAddr)
	if ip == "" {
		return Node{}, errors.New("whois: empty address")
	}
	out, err := e.Runner.Run(ctx, "tailscale", "whois", "--json", ip)
	if err != nil {
		return Node{}, err
	}
	var doc struct {
		Node struct {
			Name         string   `json:"Name"`
			ComputedName string   `json:"ComputedName"`
			Tags         []string `json:"Tags"`
			Addresses    []string `json:"Addresses"`
		} `json:"Node"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return Node{}, errors.New("whois: unparsable tailscale output")
	}
	name := strings.TrimSpace(doc.Node.ComputedName)
	if name == "" {
		name = strings.TrimSuffix(strings.TrimSpace(doc.Node.Name), ".")
		name, _, _ = strings.Cut(name, ".")
	}
	name = strings.ToLower(name)
	if name == "" {
		return Node{}, errors.New("whois: node has no name")
	}
	nodeIP := ip
	if a := preferV4(doc.Node.Addresses); a != "" {
		nodeIP = a
	}
	return Node{Name: name, Tags: doc.Node.Tags, IP: nodeIP}, nil
}

// preferV4 returns the node's first IPv4 address (relays listen on IPv4
// only), else its first address, with any prefix length cut.
func preferV4(addrs []string) string {
	first := ""
	for _, s := range addrs {
		a, _, _ := strings.Cut(strings.TrimSpace(s), "/")
		if a == "" {
			continue
		}
		if p, err := netip.ParseAddr(a); err == nil && p.Unmap().Is4() {
			return p.Unmap().String()
		}
		if first == "" {
			first = a
		}
	}
	return first
}

// tailnetIP returns s in canonical form when it is a Tailscale address
// (100.64.0.0/10 or fd7a:115c:a1e0::/48).
func tailnetIP(s string) (string, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return "", false
	}
	a = a.Unmap()
	if !tailnetV4.Contains(a) && !tailnetV6.Contains(a) {
		return "", false
	}
	return a.String(), true
}

var (
	tailnetV4 = netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10)
	tailnetV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// hostOf returns the host part of "host:port", or the input when it has no port.
func hostOf(remoteAddr string) string {
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return h
	}
	return strings.Trim(remoteAddr, "[]")
}
