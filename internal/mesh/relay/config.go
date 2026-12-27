// Package relay is the per-host fleet-mesh daemon: it accepts authenticated
// cross-host messages on tailscale0:7420 and writes them into local Claude
// Code inbox sockets, owns one reply socket per remote sender so replies and
// status frames route back, and republishes local sessions.
package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Config is the on-disk configuration (JSON). Nothing in it is a secret.
type Config struct {
	MailboxPath      string `json:"mailbox_path,omitempty"`
	ProviderBindings string `json:"provider_bindings,omitempty"`
	// Host is this host's short name as peers address it (e.g. "studio-host").
	Host string `json:"host"`
	// Hid is this host's id in the FCP registry (e.g. "node-1" for host
	// "studio-host"). The sessions publish goes to /v1/hosts/<hid>/sessions
	// with report host <hid>, because the controller looks hosts up by hid
	// only and requires the body host to equal the path. Default: Host.
	Hid string `json:"hid,omitempty"`
	// Listen is the tailnet address, "100.x.y.z:7420". Never a LAN address.
	Listen string `json:"listen"`
	// Peers maps a host name to its relay address. It is the explicit
	// override: an entry here always wins. A name with no entry is resolved
	// through the controller's GET {fcp_url}/v1/hosts (see PeerResolver); with
	// no fcp_url, or an unreachable controller, it is an error.
	Peers map[string]string `json:"peers"`
	// PeerTTL is how long a fetched /v1/hosts document is cached; default 60 s.
	PeerTTL Duration `json:"peer_ttl,omitempty"`
	// AllowTags admits tagged nodes (the standard's tag:agent-host).
	AllowTags []string `json:"allow_tags"`
	// AllowNodes is the bootstrap allowlist of short tailnet node names.
	// Design decision:
	// "bootstrap allowlist of node names now, switch to tag:agent-host when
	// the fleet-host ACL lands." Switching is: tag the nodes, then empty this.
	AllowNodes    []string `json:"allow_nodes"`
	TeammateTags  []string `json:"teammate_tags,omitempty"`
	TeammateNodes []string `json:"teammate_nodes,omitempty"`
	// ReplyDir holds one reply socket per remote sender:
	// <ReplyDir>/<from_host>/<from_session>.sock. Default $XDG_RUNTIME_DIR/fleet-mesh.
	ReplyDir string `json:"reply_dir"`
	// MaxChars caps a message body; default 4000 (wire.DefaultMaxChars).
	MaxChars int `json:"max_chars"`
	// DevLoopback admits 127.0.0.1 and also listens there; single-host tests only.
	DevLoopback bool `json:"dev_loopback"`
	// DiscoverEvery is the local session rescan period; default 15 s.
	DiscoverEvery Duration `json:"discover_every"`
	// FCPURL, when set, receives PUT /v1/hosts/<host>/sessions every rescan.
	FCPURL string `json:"fcp_url"`
	// RegistryDir overrides the Claude registry (tests). Default ~/.claude/sessions.
	RegistryDir string `json:"registry_dir,omitempty"`
	// TailscaleBin overrides the tailscale executable (tests).
	TailscaleBin string `json:"tailscale_bin,omitempty"`
	// TmuxBin overrides the tmux executable used for Codex delivery (tests).
	TmuxBin string `json:"tmux_bin,omitempty"`
}

var DefaultTeammateTags = []string{"tag:wsl"}

var DefaultTeammateNodes = []string{}

// Duration is a JSON string like "15s".
type Duration time.Duration

// UnmarshalJSON parses a Go duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON renders the duration string.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// LoadConfig reads and validates a config file.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, c.Validate()
}

// PublishHid is the FCP host id the relay publishes its sessions under.
func (c Config) PublishHid() string {
	if c.Hid != "" {
		return c.Hid
	}
	return c.Host
}

func validHid(s string) bool {
	if len(s) > 64 {
		return false
	}
	for _, ch := range s {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
			return false
		}
	}
	return true
}

// Validate fills defaults and refuses an unsafe config.
func (c *Config) Validate() error {
	if c.Host == "" {
		return errors.New("config: host is required")
	}
	if c.Hid != "" && !validHid(c.Hid) {
		return fmt.Errorf("config: hid %q must be lowercase letters, digits or '-' (it is a URL path segment)", c.Hid)
	}
	if c.Listen == "" {
		return errors.New("config: listen is required (tailnet ip:7420)")
	}
	if strings.HasPrefix(c.Listen, "0.0.0.0") || strings.HasPrefix(c.Listen, ":") || strings.HasPrefix(c.Listen, "[::]") {
		return errors.New("config: listen must be the tailnet address, never a wildcard")
	}
	if len(c.AllowTags) == 0 && len(c.AllowNodes) == 0 && len(c.TeammateTags) == 0 && len(c.TeammateNodes) == 0 && !c.DevLoopback {
		return errors.New("config: no allow_tags and no allow_nodes; nothing could ever be admitted")
	}
	if c.TeammateTags == nil {
		c.TeammateTags = append([]string(nil), DefaultTeammateTags...)
	}
	if c.TeammateNodes == nil {
		c.TeammateNodes = append([]string(nil), DefaultTeammateNodes...)
	}
	if c.ReplyDir == "" {
		base, err := defaultRuntimeDir(os.Getenv("XDG_RUNTIME_DIR"), os.Getuid(), "/run/user")
		if err != nil {
			return fmt.Errorf("config: reply_dir unset and no usable runtime directory: %w", err)
		}
		c.ReplyDir = filepath.Join(base, "fleet-mesh")
	}
	if c.MaxChars <= 0 {
		c.MaxChars = 4000
	}
	if c.DiscoverEvery <= 0 {
		c.DiscoverEvery = Duration(15 * time.Second)
	}
	if c.Peers == nil {
		c.Peers = map[string]string{}
	}
	return nil
}

func defaultRuntimeDir(xdg string, uid int, runUserRoot string) (string, error) {
	if xdg != "" {
		return xdg, nil
	}
	if runtime.GOOS != "linux" {
		return "", errors.New("XDG_RUNTIME_DIR is empty")
	}
	base := filepath.Join(runUserRoot, strconv.Itoa(uid))
	info, err := os.Lstat(base)
	if err != nil {
		return "", fmt.Errorf("XDG_RUNTIME_DIR is empty and %s is unavailable: %w", base, err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("XDG_RUNTIME_DIR is empty and %s is not a private directory", base)
	}
	return base, nil
}
