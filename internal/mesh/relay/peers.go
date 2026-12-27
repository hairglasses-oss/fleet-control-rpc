package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

// Peer resolution (MESH-12).
//
// A peer name resolves in this order:
//
//  1. cfg.Peers[name], the explicit static override. It always wins and is
//     never second-guessed by the controller.
//  2. The controller's GET {fcp_url}/v1/hosts, matched on hid, registry_name
//     or the first MagicDNS label. The address is tailnet_ip plus the relay
//     port (the port of this host's own listen address).
//
// Anything else is an error. The relay never guesses: an unknown name, an
// ambiguous name, a host without a usable tailnet IP, an unreachable
// controller with no cached answer, all fail with a message that names the
// peer and the reason, so a message can never be sent to the wrong host.

const (
	// DefaultPeerTTL is how long a fetched /v1/hosts document is served from
	// the cache before the next lookup refetches it.
	DefaultPeerTTL = 60 * time.Second
	// peerStaleGrace bounds how long past its TTL a cached document may still
	// answer when the controller is unreachable. Beyond it, lookups fail.
	peerStaleGrace = 5 * time.Minute
	// maxHostsBody caps the /v1/hosts document the relay will read.
	maxHostsBody = 4 << 20
)

// PeerSource says where a peer address came from.
type PeerSource string

const (
	// SourceStatic is a cfg.Peers entry.
	SourceStatic PeerSource = "static"
	// SourceController is a fresh /v1/hosts answer.
	SourceController PeerSource = "controller"
	// SourceControllerCache is a cached /v1/hosts answer (fresh or, when the
	// controller is down, stale within peerStaleGrace).
	SourceControllerCache PeerSource = "controller-cache"
)

// hostEntry is the slice of the controller's hostView the relay needs.
type hostEntry struct {
	Hid          string `json:"hid"`
	RegistryName string `json:"registry_name"`
	MagicDNS     string `json:"magicdns"`
	TailnetIP    string `json:"tailnet_ip"`
	// Aliases are the host's registry aliases (controller AliasIndex). A name
	// matches a row on them too, and every alias is checked against the
	// compiled-in placement-exclusion rules like the row's other names.
	Aliases []string `json:"aliases"`
	// Excluded and ExcludedReason are the controller's registry-backed placement-exclusion
	// verdict (always present in current controllers). A row without the
	// field is treated as excluded: the relay never guesses that a host is allowed.
	Excluded        *bool  `json:"excluded"`
	ExcludedReason  string `json:"excluded_reason"`
	ExcludedCode    string `json:"excluded_code"`
	PeerMailAllowed bool   `json:"peer_mail_allowed"`
}

type hostsDoc struct {
	Schema string      `json:"schema"`
	Hosts  []hostEntry `json:"hosts"`
}

// PeerResolver resolves peer host names to relay addresses.
type PeerResolver struct {
	static    map[string]string
	fcpURL    string
	port      string
	ttl       time.Duration
	allowLoop bool
	client    *http.Client
	now       func() time.Time
	mu        sync.Mutex
	hosts     []hostEntry
	fetchedAt time.Time
	haveHosts bool
}

// NewPeerResolver builds a resolver from a validated config.
func NewPeerResolver(cfg Config, client *http.Client) *PeerResolver {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	ttl := time.Duration(cfg.PeerTTL)
	if ttl <= 0 {
		ttl = DefaultPeerTTL
	}
	port := "7420"
	if _, p, err := net.SplitHostPort(cfg.Listen); err == nil && p != "" {
		port = p
	}
	return &PeerResolver{
		static:    cfg.Peers,
		fcpURL:    strings.TrimRight(cfg.FCPURL, "/"),
		port:      port,
		ttl:       ttl,
		allowLoop: cfg.DevLoopback,
		client:    client,
		now:       time.Now,
	}
}

// Resolve returns the relay address ("ip:port") for a peer name.
func (p *PeerResolver) Resolve(ctx context.Context, name string) (string, PeerSource, error) {
	if name == "" {
		return "", "", errors.New("peer: empty host name")
	}
	if err := CheckExcluded(name, name); err != nil {
		return "", "", err
	}
	if addr, ok := p.static[name]; ok {
		if addr == "" {
			return "", "", fmt.Errorf("peer %q: static entry in config peers is empty", name)
		}
		if err := p.cachedRegistryRefusal(name); err != nil {
			return "", "", err
		}
		return addr, SourceStatic, nil
	}
	if p.fcpURL == "" {
		return "", "", fmt.Errorf("peer %q: not in config peers and fcp_url is unset, so there is no controller to ask", name)
	}
	hosts, src, err := p.directory(ctx)
	if err != nil {
		return "", "", fmt.Errorf("peer %q: not in config peers and the controller directory is unavailable: %w", name, err)
	}
	e, err := matchHost(hosts, name)
	if err != nil {
		return "", "", fmt.Errorf("peer %q: %w", name, err)
	}
	if err := checkEntryExcluded(name, e); err != nil {
		return "", "", err
	}
	if addr, ok, err := p.staticForEntry(name, e); err != nil {
		return "", "", err
	} else if ok {
		return addr, SourceStatic, nil
	}
	ip, err := p.usableIP(e)
	if err != nil {
		return "", "", fmt.Errorf("peer %q (hid %s): %w", name, e.Hid, err)
	}
	return net.JoinHostPort(ip.String(), p.port), src, nil
}

func (p *PeerResolver) staticForEntry(name string, e hostEntry) (string, bool, error) {
	if len(p.static) == 0 {
		return "", false, nil
	}
	keys := make([]string, 0, len(p.static))
	for k := range p.static {
		if entryMatches(e, k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return "", false, nil
	}
	sort.Strings(keys)
	firstKey := keys[0]
	firstAddr := p.static[firstKey]
	if firstAddr == "" {
		return "", false, fmt.Errorf("peer %q (hid %s): static entry %q in config peers is empty", name, e.Hid, firstKey)
	}
	for _, k := range keys[1:] {
		addr := p.static[k]
		if addr == "" {
			return "", false, fmt.Errorf("peer %q (hid %s): static entry %q in config peers is empty", name, e.Hid, k)
		}
		if addr != firstAddr {
			return "", false, fmt.Errorf("peer %q (hid %s): ambiguous static entries in config peers (%s=%s, %s=%s)", name, e.Hid, firstKey, firstAddr, k, addr)
		}
	}
	return firstAddr, true, nil
}

// Canonical returns the name a peer is filed under. A config peers key is
// returned as given. Any other name is looked up in the controller's
// /v1/hosts (hid, registry_name or first MagicDNS label, case-insensitive)
// and answered with that host's registry_name, falling back to its MagicDNS
// label and then its hid. So "node-2" (an hid) becomes "studio-host-2". The
// same no-guessing rules as Resolve apply: unknown, ambiguous and
// controller-unavailable are errors.
func (p *PeerResolver) Canonical(ctx context.Context, name string) (string, PeerSource, error) {
	if name == "" {
		return "", "", errors.New("peer: empty host name")
	}
	if err := CheckExcluded(name, name); err != nil {
		return "", "", err
	}
	if _, ok := p.static[name]; ok {
		if err := p.cachedRegistryRefusal(name); err != nil {
			return "", "", err
		}
		return name, SourceStatic, nil
	}
	if p.fcpURL == "" {
		return "", "", fmt.Errorf("peer %q: not in config peers and fcp_url is unset, so there is no controller to ask", name)
	}
	hosts, src, err := p.directory(ctx)
	if err != nil {
		return "", "", fmt.Errorf("peer %q: not in config peers and the controller directory is unavailable: %w", name, err)
	}
	e, err := matchHost(hosts, name)
	if err != nil {
		return "", "", fmt.Errorf("peer %q: %w", name, err)
	}
	if err := checkEntryExcluded(name, e); err != nil {
		return "", "", err
	}
	if c := strings.TrimSpace(e.RegistryName); c != "" {
		return c, src, nil
	}
	if label, _, _ := strings.Cut(e.MagicDNS, "."); strings.TrimSpace(label) != "" {
		return strings.TrimSpace(label), src, nil
	}
	if c := strings.TrimSpace(e.Hid); c != "" {
		return c, src, nil
	}
	return "", "", fmt.Errorf("peer %q: the matching controller host has no hid, registry_name or magicdns", name)
}

// HID returns the short host id (e.g. "node-1", "node-2") for a host name if found in the controller's directory.
func (p *PeerResolver) HID(ctx context.Context, name string) (string, error) {
	if name == "" {
		return "", errors.New("peer: empty host name")
	}
	if p == nil || p.fcpURL == "" {
		return "", errors.New("peer: no controller configured")
	}
	hosts, _, err := p.directory(ctx)
	if err != nil {
		return "", err
	}
	e, err := matchHost(hosts, name)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(e.Hid) != "" {
		return strings.TrimSpace(e.Hid), nil
	}
	return "", errors.New("host has no hid")
}

// directory returns the host list, refetching once the TTL has passed. When
// the refetch fails, a previous answer is served only inside peerStaleGrace.
func (p *PeerResolver) directory(ctx context.Context) ([]hostEntry, PeerSource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.haveHosts && now.Sub(p.fetchedAt) < p.ttl {
		return p.hosts, SourceControllerCache, nil
	}
	hosts, err := p.fetch(ctx)
	if err == nil {
		p.hosts, p.fetchedAt, p.haveHosts = hosts, now, true
		return hosts, SourceController, nil
	}
	if p.haveHosts && now.Sub(p.fetchedAt) < p.ttl+peerStaleGrace {
		return p.hosts, SourceControllerCache, nil
	}
	return nil, "", err
}

func (p *PeerResolver) fetch(ctx context.Context) ([]hostEntry, error) {
	url := p.fcpURL + "/v1/hosts"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("GET %s: status %d: %s", url, resp.StatusCode, publishReason(resp.Body))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxHostsBody+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	if len(b) > maxHostsBody {
		return nil, fmt.Errorf("GET %s: document over %d bytes", url, maxHostsBody)
	}
	var doc hostsDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("GET %s: not a hosts document: %w", url, err)
	}
	if doc.Schema != "fleet.hosts.v1" {
		return nil, fmt.Errorf("GET %s: schema %q, want fleet.hosts.v1", url, doc.Schema)
	}
	return filterSupersededAliasRows(doc.Hosts), nil
}

func filterSupersededAliasRows(hosts []hostEntry) []hostEntry {
	if len(hosts) <= 1 {
		return hosts
	}
	out := make([]hostEntry, 0, len(hosts))
	for _, h := range hosts {
		if h.Excluded != nil && *h.Excluded && h.ExcludedCode == "no-registry-row" && isSupersededByCanonicalAlias(h.Hid, hosts) {
			continue
		}
		out = append(out, h)
	}
	return out
}

func isSupersededByCanonicalAlias(hid string, hosts []hostEntry) bool {
	hid = strings.TrimSpace(hid)
	if hid == "" {
		return false
	}
	matches := 0
	for _, c := range hosts {
		if strings.EqualFold(c.Hid, hid) || c.ExcludedCode == "no-registry-row" {
			continue
		}
		for _, al := range c.Aliases {
			if strings.EqualFold(strings.TrimSpace(al), hid) {
				matches++
				break
			}
		}
	}
	return matches == 1
}

// matchHost finds the one host whose hid, registry name, first MagicDNS label
// or registry alias equals name (case-insensitive). Zero matches and several
// distinct hosts are both errors, so an alias that collides with another
// host's name resolves to neither.
func matchHost(hosts []hostEntry, name string) (hostEntry, error) {
	var hit []hostEntry
	for _, h := range hosts {
		if entryMatches(h, name) {
			hit = append(hit, h)
		}
	}
	switch len(hit) {
	case 0:
		return hostEntry{}, errors.New("no such host in the controller's /v1/hosts and none in config peers")
	case 1:
		return hit[0], nil
	default:
		ids := make([]string, len(hit))
		for i, h := range hit {
			ids[i] = h.Hid
		}
		return hostEntry{}, fmt.Errorf("ambiguous: matches hosts %s; address by hid or add a config peers entry", strings.Join(ids, ", "))
	}
}

var tailnetCGNAT = netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10)

// usableIP accepts only a tailnet address (Tailnet CGNAT /10, or fd7a:115c:a1e0::/48
// for IPv6), plus loopback when dev_loopback is set. A missing or odd address
// is an error, never a fallback to another name.
func (p *PeerResolver) usableIP(e hostEntry) (netip.Addr, error) {
	if strings.TrimSpace(e.TailnetIP) == "" {
		return netip.Addr{}, errors.New("the controller has no tailnet_ip for this host")
	}
	ip, err := netip.ParseAddr(e.TailnetIP)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("tailnet_ip %q does not parse", e.TailnetIP)
	}
	switch {
	case tailnetCGNAT.Contains(ip):
		return ip, nil
	case ip.Is6() && netip.MustParsePrefix("fd7a:115c:a1e0::/48").Contains(ip):
		return ip, nil
	case p.allowLoop && ip.IsLoopback():
		return ip, nil
	}
	return netip.Addr{}, fmt.Errorf("tailnet_ip %s is not a tailnet address", ip)
}
