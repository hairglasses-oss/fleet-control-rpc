package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/exclude"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/hostfence"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/wire"
)

var ErrExcludedHost = errors.New("placement exclusion")

func CheckExcluded(peer string, names ...string) error {
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if r, ok := exclude.Static(model.Host{SSHAlias: n}); ok {
			return fmt.Errorf("peer %q: %w: %s", peer, ErrExcludedHost, r)
		}
	}
	return nil
}

func normalizeFenceHost(raw string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
	if hostPart, _, ok := strings.Cut(s, "/"); ok {
		s = hostPart
	}
	if label, _, ok := strings.Cut(s, "."); ok && (strings.HasSuffix(strings.ToLower(s), ".example.invalid") || strings.HasSuffix(strings.ToLower(s), ".ts."+"net")) {
		s = label
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func ClassifyAssociateHost(raw string) (string, string) {
	h := normalizeFenceHost(raw)
	switch {
	case h == "assoc-consented" || h == "assoc-consented-wsl" || h == "consented-associate" || strings.HasPrefix(h, "assoc-consented-") || strings.HasPrefix(h, "consented-associate-"):
		return "assoc-consented-wsl", "consented_associate"
	case h == "assoc-observe" || h == "assoc-observe-wsl" || h == "observe-only-associate" || strings.HasPrefix(h, "assoc-observe-") || strings.HasPrefix(h, "observe-only-associate-"):
		return "assoc-observe-wsl", "observe_only"
	default:
		return "", ""
	}
}

var hyphenOnlyPrefix = map[string]bool{"laptop-1": true, "restricted-u1": true, "restricted-u2": true, "node-7": true, "node-8": true}

func CheckProbeExcluded(peer string, names ...string) error {
	if err := CheckExcluded(peer, names...); err != nil {
		return err
	}
	prefixes, cfgErr := hostfence.Prefixes()
	if cfgErr != nil {
		return fmt.Errorf("peer %q: %w: exclusion configuration unusable, every host refused (%v; 0 live HTTP/SSH dials)", peer, ErrExcludedHost, cfgErr)
	}
	checkList := append([]string{peer}, names...)
	for _, raw := range checkList {
		h := normalizeFenceHost(raw)
		if h == "" {
			continue
		}
		if canon, role := ClassifyAssociateHost(h); role != "" {
			return fmt.Errorf("peer %q: %w: fenced associate host %s (%s; 0 live HTTP/SSH dials)", peer, ErrExcludedHost, canon, role)
		}
		if strings.Contains(h, "restricted-org") {
			return fmt.Errorf("peer %q: %w: excluded host %s (0 live HTTP/SSH dials)", peer, ErrExcludedHost, h)
		}
		for _, prefix := range prefixes {
			if h == prefix || strings.HasPrefix(h, prefix+"-") || (!hyphenOnlyPrefix[prefix] && strings.HasPrefix(h, prefix)) {
				return fmt.Errorf("peer %q: %w: excluded host %s (0 live HTTP/SSH dials)", peer, ErrExcludedHost, h)
			}
		}
	}
	return nil
}

func StageAssociateOutbox(baseDir, toHost, target string, in Inbound) (string, Result, error) {
	canon, role := ClassifyAssociateHost(toHost)
	if role == "observe_only" {
		return "", Result{
			Verdict:      "REFUSED",
			Reason:       fmt.Sprintf("%s is observe_only; task dispatch and live HTTP/SSH are forbidden", canon),
			ReceiverHost: canon,
			Target:       target,
		}, fmt.Errorf("peer %q: %w: %s is observe_only; task dispatch forbidden", toHost, ErrExcludedHost, canon)
	}
	if role != "consented_associate" {
		return "", Result{}, fmt.Errorf("peer %q: %w: not a consented associate host", toHost, ErrExcludedHost)
	}
	if baseDir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", Result{}, errors.New("associate outbox home directory unavailable")
		}
		baseDir = filepath.Join(home, ".local", "state", "agy-orch-assist", "associate-outbox")
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return "", Result{}, err
	}
	if err := os.Chmod(baseDir, 0o700); err != nil {
		return "", Result{}, err
	}
	st, err := os.Lstat(baseDir)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return "", Result{}, errors.New("associate outbox directory must be a private non-symlink directory")
	}
	msgID := in.MsgID
	if msgID == "" {
		msgID = wire.NewID()
	}
	now := time.Now().UTC()
	outPath := filepath.Join(baseDir, canon+".json")
	if ost, oerr := os.Lstat(outPath); oerr == nil && (!ost.Mode().IsRegular() || ost.Mode()&os.ModeSymlink != 0) {
		return "", Result{}, errors.New("associate outbox target is not a regular file")
	}
	doc := map[string]any{
		"schema":                 "agy-orch-assist-associate-outbox/v1",
		"created_at":             now.Format(time.RFC3339),
		"host":                   canon,
		"host_class":             role,
		"auto_send":              false,
		"dispatch_allowed":       true,
		"ssh_prohibited":         true,
		"ssh_calls_made":         0,
		"http_dials_made":        0,
		"transport":              "tier1_pull_or_offline_bundle",
		"weakest_delivery_state": "queued",
		"target":                 target,
		"from_host":              in.FromHost,
		"from_session":           in.FromSession,
		"from_name":              in.FromName,
		"message_id":             msgID,
		"correlation_id":         in.CorrelationID,
		"message":                in.Body,
		"body":                   in.Body,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", Result{}, err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(baseDir, ".outbox-")
	if err != nil {
		return "", Result{}, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(raw)
	}
	if err == nil {
		err = tmp.Sync()
	}
	_ = tmp.Close()
	if err != nil {
		return "", Result{}, err
	}
	if err = os.Rename(tmpName, outPath); err != nil {
		return "", Result{}, err
	}
	res := Result{
		Stage:         "outbox",
		ReceiverHost:  canon,
		Target:        target,
		ReceivedAt:    now,
		CorrelationID: in.CorrelationID,
		Delivery:      "queued",
		Reply:         "not_observed",
		Verdict:       "ACCEPTED",
		Reason:        "staged to 0600 associate outbox (auto_send=false; 0 live network dials)",
		MsgID:         msgID,
		ToSession:     target,
		ToName:        target,
	}
	return outPath, res, nil
}

func checkEntryExcluded(peer string, e hostEntry) error {
	if err := CheckExcluded(peer, entryNames(e)...); err != nil {
		return err
	}
	if e.PeerMailAllowed && e.Excluded != nil && *e.Excluded && e.ExcludedCode == "third-party-shared" {
		return nil
	}
	switch {
	case e.Excluded == nil:
		return fmt.Errorf("peer %q: %w: the controller row for hid %q has no excluded field, so the relay cannot tell that the host is allowed", peer, ErrExcludedHost, e.Hid)
	case *e.Excluded:
		r := strings.TrimSpace(e.ExcludedReason)
		if r == "" {
			r = "excluded by the controller registry (no reason given)"
		}
		return fmt.Errorf("peer %q: %w: %s", peer, ErrExcludedHost, r)
	}
	return nil
}

func (p *PeerResolver) cachedRegistryRefusal(peer string) error {
	p.mu.Lock()
	hosts, have := p.hosts, p.haveHosts
	p.mu.Unlock()
	if !have {
		return nil
	}
	for _, h := range hosts {
		if !entryMatches(h, peer) {
			continue
		}
		if h.Excluded != nil && *h.Excluded {
			return checkEntryExcluded(peer, h)
		}
	}
	return nil
}

func (p *PeerResolver) CachedRefusal(peer string) error { return p.cachedRegistryRefusal(peer) }

var fleetHostAliasGroups = [][]string{
	{"node-1", "studio-host"},
	{"node-2", "studio-host-2"},
	{"node-3", "studio-host-3"},
	{"node-4", "studio-host-4"},
	{"node-5", "studio-host-5", "workstation-alpha"},
	{"node-6", "studio-host-6", "workstation-beta"},
	{"node-10", "studio-host-10"},
	{"cloud-1", "gcp-jumphost-example"},
}

func SameFleetHost(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	for _, g := range fleetHostAliasGroups {
		hasA := false
		hasB := false
		for _, cand := range g {
			if strings.EqualFold(a, cand) {
				hasA = true
			}
			if strings.EqualFold(b, cand) {
				hasB = true
			}
		}
		if hasA && hasB {
			return true
		}
	}
	return false
}

func expandFleetAliases(names []string) []string {
	out := append([]string(nil), names...)
	for _, g := range fleetHostAliasGroups {
		matched := false
		for _, n := range names {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			for _, cand := range g {
				if strings.EqualFold(n, cand) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if matched {
			out = append(out, g...)
		}
	}
	return out
}

func entryNames(e hostEntry) []string {
	label, _, _ := strings.Cut(e.MagicDNS, ".")
	return expandFleetAliases(append([]string{e.Hid, e.RegistryName, label}, e.Aliases...))
}

func entryMatches(e hostEntry, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, n := range entryNames(e) {
		if n = strings.TrimSpace(n); n != "" && strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}
