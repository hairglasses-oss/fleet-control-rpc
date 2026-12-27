// Package tsauth answers "which tailnet node sent this connection" with
// `tailscale whois`, the only identity the mesh uses (CLAUDE.md: never a
// shared token between hosts). Output shape was read from a live host: Node.Name "studio-host-2.example.invalid.", Node.Tags
// null or ["tag:..."], UserProfile.LoginName; a non-tailnet address prints
// "peer not found" and exits non-zero.
package tsauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultWhoisCacheTTL is how long whois results are cached.
const DefaultWhoisCacheTTL = 30 * time.Second

// DefaultTailscaleSocket is the default path to tailscaled LocalAPI socket.
const DefaultTailscaleSocket = "/run/tailscale/tailscaled.sock"

type whoisCacheEntry struct {
	ident    Identity
	err      error
	cachedAt time.Time
}

// CachedWhois wraps a Whois resolver with a thread-safe TTL cache.
func CachedWhois(inner Whois, ttl time.Duration) Whois {
	var mu sync.Mutex
	cache := make(map[string]whoisCacheEntry)
	return func(ctx context.Context, ip string) (Identity, error) {
		mu.Lock()
		if e, ok := cache[ip]; ok && time.Since(e.cachedAt) < ttl {
			mu.Unlock()
			return e.ident, e.err
		}
		mu.Unlock()

		id, err := inner(ctx, ip)

		mu.Lock()
		if err == nil || errors.Is(err, ErrNotTailnet) {
			cache[ip] = whoisCacheEntry{ident: id, err: err, cachedAt: time.Now()}
		}
		mu.Unlock()
		return id, err
	}
}

// LocalAPIWhois attempts to query tailscaled via its LocalAPI socket.
func LocalAPIWhois(socketPath string) Whois {
	if socketPath == "" {
		socketPath = DefaultTailscaleSocket
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   3 * time.Second,
	}
	return func(ctx context.Context, ip string) (Identity, error) {
		addr := ip
		if _, _, err := net.SplitHostPort(ip); err != nil {
			addr = net.JoinHostPort(ip, "0")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/whois?addr="+addr, nil)
		if err != nil {
			return Identity{IP: ip}, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return Identity{IP: ip}, err
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return Identity{IP: ip}, err
		}
		if resp.StatusCode != http.StatusOK {
			if strings.Contains(strings.ToLower(string(out)), "peer not found") || resp.StatusCode == http.StatusNotFound {
				return Identity{IP: ip}, ErrNotTailnet
			}
			return Identity{IP: ip}, fmt.Errorf("localapi whois %s: %s", resp.Status, strings.TrimSpace(string(out)))
		}
		return Parse(ip, out)
	}
}

// Identity is what whois established about a source address.
type Identity struct {
	IP        string   `json:"ip"`
	Node      string   `json:"node"`       // short node name, e.g. studio-host-2
	FQDN      string   `json:"fqdn"`       // as whois printed it, trailing dot removed
	Tags      []string `json:"tags"`       // nil when the node is user-owned
	LoginName string   `json:"login_name"` // user-owned nodes only
	NodeID    int64    `json:"node_id"`
}

// Whois resolves one address. Tests swap it for a fake.
type Whois func(ctx context.Context, ip string) (Identity, error)

// ErrNotTailnet is returned when whois reports the address is not a peer.
var ErrNotTailnet = errors.New("address is not a tailnet peer")

type whoisJSON struct {
	Node struct {
		ID   int64    `json:"ID"`
		Name string   `json:"Name"`
		Tags []string `json:"Tags"`
	} `json:"Node"`
	UserProfile struct {
		LoginName string `json:"LoginName"`
	} `json:"UserProfile"`
}

// CLIWhois runs `tailscale whois --json <ip>`, with a 30s TTL cache and LocalAPI check.
func CLIWhois(bin string) Whois {
	if bin == "" {
		bin = "tailscale"
	}
	cli := rawCLIWhois(bin)
	local := LocalAPIWhois(DefaultTailscaleSocket)

	combined := func(ctx context.Context, ip string) (Identity, error) {
		if st, err := os.Stat(DefaultTailscaleSocket); err == nil && (st.Mode()&os.ModeSocket != 0) {
			id, err := local(ctx, ip)
			if err == nil || errors.Is(err, ErrNotTailnet) {
				return id, err
			}
		}
		return cli(ctx, ip)
	}

	return CachedWhois(combined, DefaultWhoisCacheTTL)
}

func rawCLIWhois(bin string) Whois {
	return func(ctx context.Context, ip string) (Identity, error) {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, bin, "whois", "--json", ip)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		cmd.WaitDelay = 2 * time.Second
		out, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) && strings.Contains(strings.ToLower(string(ee.Stderr)+string(out)), "peer not found") {
				return Identity{IP: ip}, ErrNotTailnet
			}
			return Identity{IP: ip}, fmt.Errorf("tailscale whois: %w", err)
		}
		return Parse(ip, out)
	}
}

// Parse decodes whois JSON.
func Parse(ip string, out []byte) (Identity, error) {
	if strings.Contains(strings.ToLower(string(out)), "peer not found") {
		return Identity{IP: ip}, ErrNotTailnet
	}
	var w whoisJSON
	if err := json.Unmarshal(out, &w); err != nil {
		return Identity{IP: ip}, fmt.Errorf("whois output: %w", err)
	}
	if w.Node.Name == "" {
		return Identity{IP: ip}, errors.New("whois output has no Node.Name")
	}
	fqdn := strings.TrimSuffix(w.Node.Name, ".")
	short := fqdn
	if i := strings.IndexByte(fqdn, '.'); i > 0 {
		short = fqdn[:i]
	}
	return Identity{IP: ip, Node: short, FQDN: fqdn, Tags: w.Node.Tags, LoginName: w.UserProfile.LoginName, NodeID: w.Node.ID}, nil
}

// Policy decides who may deliver into this host.
type Policy struct {
	// AllowTags admits any node carrying one of these tags (the standard:
	// tag:agent-host). Observed: no fleet node is tagged yet.
	AllowTags []string
	// AllowNodes is the bootstrap list of short node names admitted while the
	// fleet is untagged. Empty means tags only.
	AllowNodes    []string
	TeammateTags  []string
	TeammateNodes []string
	// DevLoopback admits 127.0.0.1/::1 as node "localhost" for single-host
	// tests. Never set in a deployed unit.
	DevLoopback bool
}

// Decision is the auth outcome, logged whatever it is.
type Decision struct {
	Allowed  bool     `json:"allowed"`
	Teammate bool     `json:"teammate,omitempty"`
	Reason   string   `json:"reason"`
	Ident    Identity `json:"identity"`
}

// Authenticate resolves and judges the source of a connection. A whois that
// cannot answer is a denial with a distinct reason, never an allow.
func (p Policy) Authenticate(ctx context.Context, whois Whois, remoteAddr string) Decision {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return Decision{Reason: "remote address is not an IP: " + host}
	}
	if ip.IsLoopback() {
		if p.DevLoopback {
			return Decision{Allowed: true, Reason: "dev loopback", Ident: Identity{IP: host, Node: "localhost", FQDN: "localhost"}}
		}
		return Decision{Reason: "loopback source refused (DevLoopback off)", Ident: Identity{IP: host}}
	}
	id, err := whois(ctx, host)
	if errors.Is(err, ErrNotTailnet) {
		return Decision{Reason: "not a tailnet peer", Ident: id}
	}
	if err != nil {
		return Decision{Reason: "whois UNKNOWN: " + err.Error(), Ident: id}
	}
	for _, n := range p.TeammateNodes {
		if strings.EqualFold(n, id.Node) {
			return Decision{Allowed: true, Teammate: true, Reason: "teammate node " + id.Node, Ident: id}
		}
	}
	for _, t := range id.Tags {
		for _, want := range p.TeammateTags {
			if t == want {
				return Decision{Allowed: true, Teammate: true, Reason: "teammate tag " + t, Ident: id}
			}
		}
	}
	for _, t := range id.Tags {
		for _, want := range p.AllowTags {
			if t == want {
				return Decision{Allowed: true, Reason: "tag " + t, Ident: id}
			}
		}
	}
	for _, n := range p.AllowNodes {
		if strings.EqualFold(n, id.Node) {
			return Decision{Allowed: true, Reason: "bootstrap allow_nodes " + id.Node, Ident: id}
		}
	}
	return Decision{Reason: fmt.Sprintf("node %s has no admitted tag (%v) and is not in allow_nodes", id.Node, id.Tags), Ident: id}
}
