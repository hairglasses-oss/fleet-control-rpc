package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The Claude account slot a host runs under. Published on every report as seven
// facts (all present; an empty value means "not named"):
//
//	claude_slot.slot         slot id, e.g. acct-03 (charset [A-Za-z0-9._-], <= 48)
//	claude_slot.slot_source  where the slot id came from: config_dir | install_record |
//	                         acct_token_stat, or "" exactly when slot is "". Slot ids are
//	                         per surface (the roster and the autorotate journal number
//	                         differently), so the id is never published without it.
//	claude_slot.auth_method  authMethod from `claude auth status --json`
//	claude_slot.email_sha8   first 8 hex of sha256(lower(trim(email))); never the email
//	claude_slot.forced       "true" when the force-setup-token marker exists
//	claude_slot.source       auth_status | install_record | force_marker | acct_token_stat | unknown
//	claude_slot.observed_at  RFC 3339 UTC time the answering source was read
//
// Sources, first that answers wins:
//
//	auth_status      `claude-real auth status --json`, else `claude auth status --json`
//	                 when claude-real is not installed. Run at most once per
//	                 ClaudeAuthTTL (15 min), failures included, with a 5 s timeout.
//	install_record   ~/.config/claude/oauth-token.install-record, written by
//	                 the harness's hg-claude-token-provision as JSON
//	                 {slot, sha16, installed_at, backup, preexisting}. Only the
//	                 `slot` key is decoded (sha16, a token fingerprint, is not);
//	                 the record answers by existing, and names the slot of the
//	                 globally installed token. When auth_status answers and
//	                 CLAUDE_CONFIG_DIR names no slot, the record's slot is used
//	                 with slot_source=install_record: the installed token's slot,
//	                 not proof that it is the logged-in account.
//	force_marker     $HG_CLAUDE_FORCE_MARKER or ~/.config/claude/force-setup-token
//	                 (the launcher's hg_claude_store_state in the harness
//	                 bin/hg-claude-launch): stat only.
//	acct_token_stat  stat of ~/.claude-acct/<slot>/oauth-token for the one slot
//	                 that can be named: CLAUDE_CONFIG_DIR=~/.claude-acct/<slot>, else
//	                 the only slot holding a token file. Stat only.
//
// No token file is ever opened, hashed or printed.
const (
	FactClaudeSlot       = "claude_slot.slot"
	FactClaudeSlotSource = "claude_slot.slot_source"
	FactClaudeAuthMethod = "claude_slot.auth_method"
	FactClaudeEmailSHA8  = "claude_slot.email_sha8"
	FactClaudeForced     = "claude_slot.forced"
	FactClaudeSource     = "claude_slot.source"
	FactClaudeObservedAt = "claude_slot.observed_at"

	ClaudeSrcAuthStatus    = "auth_status"
	ClaudeSrcInstallRec    = "install_record"
	ClaudeSrcForceMarker   = "force_marker"
	ClaudeSrcAcctTokenStat = "acct_token_stat"
	ClaudeSrcUnknown       = "unknown"

	// Values of claude_slot.slot_source.
	SlotSrcConfigDir     = "config_dir"
	SlotSrcInstallRecord = "install_record"
	SlotSrcAcctTokenStat = "acct_token_stat"

	// maxInstallRecord bounds the install record and auth cache reads; the
	// real files are ~150 B.
	maxInstallRecord = 4096

	// ClaudeAuthTTL is the minimum time between two `auth status` runs.
	ClaudeAuthTTL = 15 * time.Minute
	// claudeAuthTimeout bounds one `auth status` run (both binaries together).
	claudeAuthTimeout = 5 * time.Second
)

// claudeSlotRE is the charset for a slot id and an auth method.
var claudeSlotRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)

// authEntry is the cached outcome of the last `auth status` attempt. It holds
// the hash, never the email.
type authEntry struct {
	At     time.Time `json:"at"`
	OK     bool      `json:"ok"`
	Method string    `json:"method,omitempty"`
	SHA8   string    `json:"email_sha8,omitempty"`
}

var (
	authMu    sync.Mutex
	authCache = map[string]authEntry{} // keyed by home dir, so tests do not share
)

// DefaultClaudeAuthCachePath is $XDG_CACHE_HOME/fleet-host-probe/claude-auth.json,
// else ~/.cache/...; empty when neither is known.
func DefaultClaudeAuthCachePath(getenv func(string) string) string {
	if x := getenv("XDG_CACHE_HOME"); x != "" {
		return filepath.Join(x, "fleet-host-probe", "claude-auth.json")
	}
	if h := getenv("HOME"); h != "" {
		return filepath.Join(h, ".cache", "fleet-host-probe", "claude-auth.json")
	}
	return ""
}

// emailSHA8 is sha256(lower(trim(email)))[:8] as hex; "" for an empty email.
func emailSHA8(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:])[:8]
}

// parseAuthStatus reads `auth status --json`. It answers only for a logged-in
// account that carries an auth method or an email; the email is reduced to its
// hash here and goes no further.
func parseAuthStatus(out []byte) (method, sha8 string, ok bool) {
	var d struct {
		LoggedIn   *bool  `json:"loggedIn"`
		Email      string `json:"email"`
		AuthMethod string `json:"authMethod"`
	}
	if json.Unmarshal(out, &d) != nil || d.LoggedIn == nil || !*d.LoggedIn {
		return "", "", false
	}
	if claudeSlotRE.MatchString(d.AuthMethod) {
		method = d.AuthMethod
	}
	sha8 = emailSHA8(d.Email)
	if method == "" && sha8 == "" {
		return "", "", false
	}
	return method, sha8, true
}

func isNotInstalled(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

// runAuthStatus runs auth status once (claude-real, else claude) under the
// 5 s budget. It never returns output or error text: only the parsed result.
func runAuthStatus(ctx context.Context, src Source) (method, sha8 string, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, claudeAuthTimeout)
	defer cancel()
	for _, bin := range []string{"claude-real", "claude"} {
		out, err := src.Run(ctx, bin, "auth", "status", "--json")
		if err == nil {
			return parseAuthStatus(out)
		}
		if !isNotInstalled(err) {
			return "", "", false
		}
	}
	return "", "", false
}

func readAuthEntry(path string) (authEntry, bool) {
	if path == "" {
		return authEntry{}, false
	}
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() || fi.Size() > maxInstallRecord {
		return authEntry{}, false
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) > maxInstallRecord {
		return authEntry{}, false
	}
	var e authEntry
	if json.Unmarshal(b, &e) != nil || e.At.IsZero() {
		return authEntry{}, false
	}
	if e.Method != "" && !claudeSlotRE.MatchString(e.Method) {
		e.Method = ""
	}
	if e.SHA8 != "" && !sha8RE.MatchString(e.SHA8) {
		e.SHA8 = ""
	}
	return e, true
}

var sha8RE = regexp.MustCompile(`^[0-9a-f]{8}$`)

func writeAuthEntry(path string, e authEntry) {
	if path == "" {
		return
	}
	b, err := json.Marshal(e)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".claude-auth-*.tmp") // 0600
	if err != nil {
		return
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

// cachedAuthStatus returns the last attempt if it is younger than the TTL,
// else runs one and records it (in memory, and in cachePath when set).
func cachedAuthStatus(ctx context.Context, src Source, home, cachePath string, now time.Time) authEntry {
	authMu.Lock()
	defer authMu.Unlock()
	fresh := func(e authEntry) bool { return !e.At.After(now) && now.Sub(e.At) < ClaudeAuthTTL }
	if e, ok := authCache[home]; ok && fresh(e) {
		return e
	}
	if e, ok := readAuthEntry(cachePath); ok && fresh(e) {
		authCache[home] = e
		return e
	}
	method, sha8, ok := runAuthStatus(ctx, src)
	e := authEntry{At: now.UTC(), OK: ok, Method: method, SHA8: sha8}
	authCache[home] = e
	writeAuthEntry(cachePath, e)
	return e
}

// slotFromConfigDir names the slot when dir is ~/.claude-acct/<slot>.
func slotFromConfigDir(dir string) string {
	dir = filepath.Clean(dir)
	if dir == "." || filepath.Base(filepath.Dir(dir)) != ".claude-acct" {
		return ""
	}
	if s := filepath.Base(dir); claudeSlotRE.MatchString(s) {
		return s
	}
	return ""
}

type claudeSlot struct {
	slot, slotSource, method, sha8, source string
	forced                                 bool
	at                                     time.Time
}

// smallRegular reports whether path (symlinks followed) is a regular file of at
// most max bytes. It gates every content read here: a FIFO, a device or a
// symlink to /dev/zero at a read path would otherwise block or read forever.
// A source that cannot stat is never read.
func smallRegular(src Source, path string, max int64) bool {
	fi, ok, err := statOf(src, path)
	return ok && err == nil && fi.Mode().IsRegular() && fi.Size() <= max
}

// installRecordSlot returns the `slot` key of the install record, or "" when
// the record is absent, not a small regular file, unreadable, oversized, not
// JSON or names no valid slot. No other key is decoded and nothing read here
// is returned or logged.
func installRecordSlot(src Source, path string) string {
	if !smallRegular(src, path, maxInstallRecord) {
		return ""
	}
	b, err := src.ReadFile(path)
	if err != nil || len(b) > maxInstallRecord {
		return ""
	}
	var rec struct {
		Slot string `json:"slot"`
	}
	if json.Unmarshal(b, &rec) != nil || !claudeSlotRE.MatchString(rec.Slot) {
		return ""
	}
	return rec.Slot
}

func (c claudeSlot) publish(facts map[string]string) {
	facts[FactClaudeSlot] = c.slot
	facts[FactClaudeSlotSource] = ""
	if c.slot != "" {
		facts[FactClaudeSlotSource] = c.slotSource
	}
	facts[FactClaudeAuthMethod] = c.method
	facts[FactClaudeEmailSHA8] = c.sha8
	facts[FactClaudeForced] = "false"
	if c.forced {
		facts[FactClaudeForced] = "true"
	}
	facts[FactClaudeSource] = c.source
	facts[FactClaudeObservedAt] = c.at.UTC().Format(time.RFC3339)
}

func exists(src Source, path string) bool {
	_, ok, err := statOf(src, path)
	return ok && err == nil
}

func collectClaudeSlot(ctx context.Context, src Source, o Options, now time.Time, facts map[string]string) {
	home := o.getenv("HOME")
	markerPath := o.getenv("HG_CLAUDE_FORCE_MARKER")
	if markerPath == "" && home != "" {
		markerPath = filepath.Join(home, ".config", "claude", "force-setup-token")
	}
	forced := markerPath != "" && exists(src, markerPath)
	cfgSlot := slotFromConfigDir(o.getenv("CLAUDE_CONFIG_DIR"))
	c := claudeSlot{source: ClaudeSrcUnknown, forced: forced, at: now}

	recPath := ""
	if home != "" {
		recPath = filepath.Join(home, ".config", "claude", "oauth-token.install-record")
	}
	switch e := cachedAuthStatus(ctx, src, home, o.ClaudeAuthCache, now); {
	case e.OK:
		c = claudeSlot{slot: cfgSlot, slotSource: SlotSrcConfigDir, method: e.Method, sha8: e.SHA8, source: ClaudeSrcAuthStatus, forced: forced, at: e.At}
		if cfgSlot == "" && recPath != "" {
			c.slot, c.slotSource = installRecordSlot(src, recPath), SlotSrcInstallRecord
		}
	case recPath != "" && exists(src, recPath):
		c.source = ClaudeSrcInstallRec
		c.slot, c.slotSource = installRecordSlot(src, recPath), SlotSrcInstallRecord
	case forced:
		c.source = ClaudeSrcForceMarker
	case home != "":
		if slot := acctTokenSlot(src, home, cfgSlot); slot != "" {
			c.slot, c.slotSource, c.source = slot, SlotSrcAcctTokenStat, ClaudeSrcAcctTokenStat
		}
	}
	c.publish(facts)
}

// acctTokenSlot names the slot whose oauth-token file exists: cfgSlot when
// that one has a token, else the only slot that has one. Stat only.
func acctTokenSlot(src Source, home, cfgSlot string) string {
	if cfgSlot != "" {
		if fi, ok, err := statOf(src, filepath.Join(home, ".claude-acct", cfgSlot, "oauth-token")); ok && err == nil && fi.Mode().IsRegular() {
			return cfgSlot
		}
		return ""
	}
	matches, err := src.Glob(filepath.Join(home, ".claude-acct", "*", "oauth-token"))
	if err != nil {
		return ""
	}
	var slots []string
	for _, m := range matches {
		s := filepath.Base(filepath.Dir(m))
		if fi, ok, err := statOf(src, m); ok && err == nil && fi.Mode().IsRegular() && claudeSlotRE.MatchString(s) {
			slots = append(slots, s)
		}
	}
	if len(slots) == 1 {
		return slots[0]
	}
	return ""
}
