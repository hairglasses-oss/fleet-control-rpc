package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/wire"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// Mesh holds what the tools need: the relay config (peers, this host) and
// the identity of the session this MCP process serves.
type Mesh struct {
	Cfg                 relay.Config
	SelfSession         string
	SelfName            string
	SelfSessionResolver func() (string, string)
	replySender         func(string, string) (string, error)
	// HandoffDir is the st.shared handoff root, default /shared/handoff
	// (the fleet standard). Absent means fleet_handoff is UNAVAILABLE.
	HandoffDir string
	// SharedHealth is where fleet_handoff reads the st.shared verdict
	// (probe.JuiceFSHealthPath) before copying; nil reads the live host.
	SharedHealth probe.Source
	Client       *http.Client
	Now          func() time.Time

	// Journal, when set, receives one RefusalLine per placement-exclusion refusal (the MCP
	// server points it at the user journal; nil writes nothing).
	Journal func(line string)

	// Rsync is a deprecated compatibility hook. Handoff never invokes it.
	Rsync func(ctx context.Context, src, toHost, dest string) error

	// NoRsyncFallback is retained for compatibility and ignored: handoffs always fail closed.
	NoRsyncFallback bool

	selfMu sync.Mutex

	resolverOnce sync.Once
	resolver     *relay.PeerResolver // hid / alias -> canonical peer, via the controller's /v1/hosts

	clientOnce sync.Once // guards the lazy default for Client; RelayStatus calls client() from several goroutines
}

func (m *Mesh) selfIdentity() (string, string) {
	m.selfMu.Lock()
	defer m.selfMu.Unlock()
	if m.SelfSessionResolver != nil && (m.SelfSession == "" || strings.HasPrefix(m.SelfSession, "cli:")) {
		sid, name := m.SelfSessionResolver()
		if sid != "" && !strings.HasPrefix(sid, "cli:") {
			m.SelfSession = sid
			if name != "" {
				m.SelfName = name
			}
		} else if m.SelfSession == "" && sid != "" {
			m.SelfSession = sid
			if m.SelfName == "" {
				m.SelfName = name
			}
		}
	}
	return m.SelfSession, m.SelfName
}

// client returns m.Client, setting a 10 s default once when the caller left it nil.
// Safe for concurrent use: the write happens inside clientOnce, and every later read
// is ordered after it by the Once.
func (m *Mesh) client() *http.Client {
	m.clientOnce.Do(func() {
		if m.Client == nil {
			m.Client = &http.Client{Timeout: 10 * time.Second}
		}
	})
	return m.Client
}

// Agent is one row of fleet_list_agents.
type Agent struct {
	Discovery      *relay.DiscoverySnapshot `json:"discovery"`
	MailboxEnabled bool                     `json:"mailbox_enabled"`
	ThreadID       string                   `json:"thread_id,omitempty"`
	IdentitySource string                   `json:"identity_source,omitempty"`
	ProcessID      string                   `json:"process_id,omitempty"`
	Host           string                   `json:"host"`
	SessionID      string                   `json:"session_id"`
	Name           string                   `json:"name"`
	Tool           string                   `json:"tool"`
	Status         string                   `json:"status"`
	Inbox          string                   `json:"inbox"`
	// Inbound is the receiver's derived crossSessionInbound; see
	// discover.Session. Empty when the host's relay predates the field.
	Inbound       string `json:"inbound,omitempty"`
	InboundSource string `json:"inbound_source,omitempty"`
	InboundReason string `json:"inbound_reason,omitempty"`
	Cwd           string `json:"cwd,omitempty"`
	Tmux          string `json:"tmux,omitempty"`
	Address       string `json:"address"` // "<host>/<session_id>", what fleet_send_message takes
}

// hostsReport is one host's answer or failure.
type hostsReport struct {
	Discovery *relay.DiscoverySnapshot `json:"discovery,omitempty"`
	Host      string                   `json:"host"`
	Agents    int                      `json:"agents"`
	Error     string                   `json:"error,omitempty"`
	Observed  time.Time                `json:"observed_at,omitempty"`
}

// peer resolves a host name to its canonical name and relay address. A config
// peers key is used as given. Any other name (an hid such as "node-2", or a
// MagicDNS label) is mapped through the controller's /v1/hosts to the host's
// registry_name ("studio-host-2"); the address is then that name's config
// peers entry, or the controller's tailnet_ip when the controller has one.
// Unknown, ambiguous or unresolvable names are errors, never a guess.
//
// Peer is the same resolution for callers outside the MCP tools
// (`fleet-mesh send`).
func (m *Mesh) Peer(ctx context.Context, host string) (canon, addr string, err error) {
	return m.peer(ctx, host)
}

func (m *Mesh) peer(ctx context.Context, host string) (canon, addr string, err error) {
	canon, addr, err = m.peerResolve(ctx, host)
	if errors.Is(err, relay.ErrExcludedHost) && m.Journal != nil {
		sid, _ := m.selfIdentity()
		m.Journal(RefusalLine(m.Cfg.Host, sid, host, "", "mcp", err))
	}
	return canon, addr, err
}

// RefusalLine renders an placement-exclusion refusal in the relay unit's own deliver-line shape
// (slog JSON: time, level WARN, msg and event "deliver", verdict
// "refused_excluded"), so one Loki query covers the relay journal and the
// short-lived send/MCP processes. via names the process that refused.
func RefusalLine(fromHost, fromSession, toHost, toSession, via string, err error) string {
	var b strings.Builder
	slog.New(slog.NewJSONHandler(&b, nil)).Warn("deliver", "event", "deliver", "verdict", "refused_excluded",
		"from_host", fromHost, "from_session", fromSession, "to_host", toHost, "to_session", toSession,
		"via", via, "reason", err.Error())
	return strings.TrimRight(b.String(), "\n")
}

// HandoffRefusalLine renders the journal line for a fleet_handoff the st.shared
// health preflight refused: event=handoff, verdict=refused_shared_health, with
// the probe's detail. Same slog JSON shape as RefusalLine, so the fleet-mesh
// Alloy matcher ships it without new config.
func HandoffRefusalLine(fromHost, fromSession, toHost, toSession, detail string) string {
	var b strings.Builder
	slog.New(slog.NewJSONHandler(&b, nil)).Warn("handoff", "event", "handoff", "verdict", "refused_shared_health",
		"from_host", fromHost, "from_session", fromSession, "to_host", toHost, "to_session", toSession,
		"via", "mcp", "reason", detail)
	return strings.TrimRight(b.String(), "\n")
}

func (m *Mesh) peerResolve(ctx context.Context, host string) (canon, addr string, err error) {
	// an excluded host is refused before any lookup, config peers included.
	if err := relay.CheckExcluded(host, host); err != nil {
		return "", "", err
	}
	if a, ok := m.Cfg.Peers[host]; ok {
		// The controller's registry verdict applies to config peers too, from a
		// directory answer this process already holds (never fetched for this).
		if m.resolver != nil {
			if err := m.resolver.CachedRefusal(host); err != nil {
				return "", "", err
			}
		}
		return host, a, nil
	}
	m.resolverOnce.Do(func() { m.resolver = relay.NewPeerResolver(m.Cfg, m.client()) })
	canon, _, err = m.resolver.Canonical(ctx, host)
	if errors.Is(err, relay.ErrExcludedHost) {
		return "", "", err
	}
	if err != nil {
		return "", "", fmt.Errorf("no peer named %q (peers: %s): %v", host, strings.Join(m.peerNames(), ","), err)
	}
	if a, ok := m.Cfg.Peers[canon]; ok {
		return canon, a, nil
	}
	a, _, err := m.resolver.Resolve(ctx, canon)
	if err != nil {
		return "", "", fmt.Errorf("peer %q is %q in the controller, which is not in config peers (%s) and has no usable address: %v", host, canon, strings.Join(m.peerNames(), ","), err)
	}
	return canon, a, nil
}

func (m *Mesh) fetchSessions(ctx context.Context, host string) (string, discover.Report, error) {
	host, addr, err := m.peer(ctx, host)
	if err != nil {
		return "", discover.Report{}, err
	}
	rep, err := m.getSessions(ctx, addr)
	return host, rep, err
}

func (m *Mesh) getSessions(ctx context.Context, addr string) (discover.Report, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/sessions", nil)
	if err != nil {
		return discover.Report{}, err
	}
	resp, err := m.client().Do(req)
	if err != nil {
		return discover.Report{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return discover.Report{}, fmt.Errorf("relay %s answered %d: %s", addr, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var rep discover.Report
	if err := json.Unmarshal(b, &rep); err != nil {
		return discover.Report{}, fmt.Errorf("relay %s: bad report: %v", addr, err)
	}
	return rep, nil
}

func (m *Mesh) peerNames() []string {
	n := make([]string, 0, len(m.Cfg.Peers))
	for k := range m.Cfg.Peers {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// ListAgents queries every peer (or one host) and flattens the rows.
func (m *Mesh) ListAgents(ctx context.Context, host string) (map[string]any, error) {
	hosts := m.peerNames()
	if host != "" {
		hosts = []string{host}
	}
	var agents []Agent
	var reports []hostsReport
	for _, h := range hosts {
		if err := relay.CheckProbeExcluded(h, h); err != nil {
			reports = append(reports, hostsReport{Host: h, Error: err.Error()})
			continue
		}
		canon, rep, snapshot, err := m.fetchAgentSnapshot(ctx, h)
		if err == nil {
			h = canon
		}
		hr := hostsReport{Host: h}
		if err != nil {
			hr.Error = err.Error()
			reports = append(reports, hr)
			continue
		}
		hr.Agents, hr.Observed = len(rep.Sessions), rep.ObservedAt
		hr.Discovery = snapshot
		reports = append(reports, hr)
		for _, s := range rep.Sessions {
			agents = append(agents, Agent{Discovery: snapshot, MailboxEnabled: s.MailboxEnabled, ThreadID: s.ThreadID, IdentitySource: s.IdentitySource, ProcessID: s.ProcessID, Host: h, SessionID: s.SessionID, Name: s.Name, Tool: s.Tool, Status: s.Status, Inbox: s.Inbox, Inbound: s.Inbound, InboundSource: s.InboundSource, InboundReason: s.InboundReason, Cwd: s.Cwd, Tmux: s.Tmux, Address: h + "/" + s.SessionID})
		}
	}
	return map[string]any{"agents": agents, "hosts": reports, "note": "address a session as <host>/<session_id>; names are not unique. discovery identifies the relay's local cached scan, not FCP publication or current delivery proof; old relays have UNKNOWN freshness. A session can exit or change identity between list and send. mailbox_enabled is explicit native-owner opt-in to durable pull. inbox uds may permit Claude native delivery; tmux is attachment metadata only and is never injected. No mailbox binding means no durable delivery. inbound = the receiver's configured crossSessionInbound, not readiness: accept permits an attempt, hold shows a notice, refuse is answered REFUSED_BY_RECEIVER without dialing, unknown means no value or an unreadable layer (inbound_reason says which)."}, nil
}

// SendMessage posts a text message to <host>/<session>.
func (m *Mesh) SendMessage(ctx context.Context, to, body, fromName string) (map[string]any, error) {
	return m.sendMessage(ctx, to, body, fromName, false)
}

func (m *Mesh) SendRequiringReply(ctx context.Context, to, body, fromName string) (map[string]any, error) {
	return m.sendMessage(ctx, to, body, fromName, true)
}

func (m *Mesh) sendMessage(ctx context.Context, to, body, fromName string, requireReply bool) (map[string]any, error) {
	cleanTo := strings.TrimPrefix(strings.TrimSpace(to), "@")
	host, target, ok := strings.Cut(cleanTo, "/")
	if !ok || host == "" || target == "" {
		return nil, errors.New("to must be <host>/<session_id-or-name>")
	}
	if discover.IsHazard5CID(target) {
		return nil, errors.New("hazard_5_banned_cid_refused")
	}
	sid, sname := m.selfIdentity()
	if requireReply {
		if _, role := relay.ClassifyAssociateHost(host); role != "" {
			return nil, errors.New("reply route unavailable for associate outbox")
		}
		if !discover.IsNativeSessionID(target) {
			return nil, errors.New("reply route requires an exact session ID")
		}
		resolve := m.replySender
		if resolve == nil {
			resolve = discover.ReplySender
		}
		proven, err := resolve(m.Cfg.ProviderBindings, m.Cfg.Host)
		if err != nil {
			return nil, err
		}
		if !discover.IsNativeSessionID(proven) || (sid != "" && !strings.HasPrefix(sid, "cli:") && sid != proven) {
			return nil, errors.New("sender session differs from the native owner")
		}
		sid = proven
		ready, err := m.mailboxRequestFor(ctx, sid, http.MethodGet, "/ready", nil)
		if err != nil {
			return nil, err
		}
		if ready["ready"] != true || ready["session_id"] != sid {
			return nil, errors.New("reply mailbox readiness unconfirmed")
		}
	}
	if fromName == "" {
		fromName = sname
	}
	fromName = wire.SafeName(fromName, 79-len(m.Cfg.Host))
	if fromName == "" {
		fromName = sid
	}
	if canonAssoc, assocRole := relay.ClassifyAssociateHost(host); assocRole != "" {
		if assocRole == "observe_only" {
			err := fmt.Errorf("peer %q: %w: %s is observe_only; task dispatch forbidden", host, relay.ErrExcludedHost, canonAssoc)
			if m.Journal != nil {
				m.Journal(RefusalLine(m.Cfg.Host, sid, host, target, "mcp", err))
			}
			return nil, err
		}
		in := relay.Inbound{FromHost: m.Cfg.Host, FromSession: sid, FromName: fromName, Body: body}
		outPath, res, err := relay.StageAssociateOutbox("", canonAssoc, target, in)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"http": 202, "result": res, "to": canonAssoc + "/" + target, "from": m.Cfg.Host + "/" + fromName, "bytes": len(body), "outbox_path": outPath, "auto_send": false}
		if host != canonAssoc {
			out["to_requested"] = to
		}
		return out, nil
	}
	if err := relay.CheckProbeExcluded(host, host); err != nil {
		if m.Journal != nil {
			m.Journal(RefusalLine(m.Cfg.Host, sid, host, target, "mcp", err))
		}
		return nil, err
	}
	requested := host
	host, addr, err := m.peer(ctx, host)
	if err != nil {
		return nil, err
	}
	in := relay.Inbound{FromHost: m.Cfg.Host, FromSession: sid, FromName: fromName, Body: body}
	if requireReply {
		in.RequireReply = true
		in.MsgID = wire.NewID()
		in.CorrelationID = in.MsgID
	}
	res, code, err := relay.PostInbox(ctx, m.client(), addr, target, in)
	if err != nil {
		if requireReply {
			return nil, fmt.Errorf("delivery unknown for %s to %s/%s, message %s: %w", sid, host, target, in.MsgID, err)
		}
		return nil, fmt.Errorf("relay %s unreachable: %v", addr, err)
	}
	out := map[string]any{"http": code, "result": res, "to": host + "/" + target, "from": m.Cfg.Host + "/" + fromName, "bytes": len(body), "note": "ACCEPTED means durable storage; QUEUED means native queue acceptance. Observation, acknowledgment and reply require separate evidence from " + host + "/<name> is the delivery proof."}
	if requested != host {
		out["to_requested"] = to
	}
	if requireReply {
		out["from"] = m.Cfg.Host + "/" + sid
		out["message_id"] = in.MsgID
		out["correlation_id"] = in.CorrelationID
		if res.Verdict == "ACCEPTED" && (code != 202 || res.ToSession != target || res.MsgID != in.MsgID || res.CorrelationID != in.CorrelationID || res.ReceiverHost != host) {
			return nil, fmt.Errorf("delivery unknown for message %s: receiver receipt mismatch", in.MsgID)
		}
	}
	return out, nil
}

// AttachHint returns the ssh+tmux line that attaches to a session.
func (m *Mesh) AttachHint(ctx context.Context, host, session string) (map[string]any, error) {
	host, rep, err := m.fetchSessions(ctx, host)
	if err != nil {
		return nil, err
	}
	var hits []discover.Session
	for _, s := range rep.Sessions {
		if s.SessionID == session || s.Name == session {
			hits = append(hits, s)
		}
	}
	if len(hits) == 0 {
		return nil, fmt.Errorf("no live session %q on %s", session, host)
	}
	if len(hits) > 1 && hits[0].SessionID != session {
		return nil, fmt.Errorf("%d sessions on %s are named %q; pass the session_id", len(hits), host, session)
	}
	s := hits[0]
	if s.Tmux == "" {
		return map[string]any{"host": host, "session_id": s.SessionID, "name": s.Name, "attach": "", "reason": "no tmux pane recorded for this session (it runs outside tmux or the registry row has no tmux field)"}, nil
	}
	sock, target := discover.SplitTmuxTarget(s.Tmux)
	tsess := target
	if i := strings.Index(target, ":"); i > 0 {
		tsess = target[:i]
	}
	cmd := "tmux attach -t " + shellQuote(tsess)
	if sock != "" {
		cmd = "tmux -L " + shellQuote(sock) + " attach -t " + shellQuote(tsess)
	}
	return map[string]any{"host": host, "session_id": s.SessionID, "name": s.Name, "tmux": s.Tmux, "attach": "ssh -t " + host + " " + cmd, "note": "placed sessions: the tmux socket name (-L) is the stable key; session names get renamed by the launcher (fleet-controller, 2026-11-07)"}, nil
}

func shellQuote(s string) string {
	if strings.IndexFunc(s, func(r rune) bool {
		return !(r == '-' || r == '_' || r == '.' || r == ':' || r == '@' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ShortHID resolves a host identifier or hostname to its short hid (e.g. "node-1", "node-2", "node-3").
func ShortHID(h string) string {
	h = strings.TrimSpace(h)
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	switch strings.ToLower(h) {
	case "studio-host", "studio-host-1", "node-1":
		return "node-1"
	case "studio-host-2", "node-2":
		return "node-2"
	case "studio-host-3", "node-3":
		return "node-3"
	case "studio-host-4", "node-4":
		return "node-4"
	case "studio-host-5", "node-5", "workstation-alpha":
		return "node-5"
	case "studio-host-6", "node-6", "workstation-beta":
		return "node-6"
	case "studio-host-10", "node-10":
		return "node-10"
	default:
		return h
	}
}

func (m *Mesh) controllerHID(ctx context.Context, host string) (string, bool) {
	if m.Cfg.FCPURL != "" {
		m.resolverOnce.Do(func() { m.resolver = relay.NewPeerResolver(m.Cfg, m.client()) })
	}
	if m.resolver != nil {
		if hid, err := m.resolver.HID(ctx, host); err == nil && hid != "" {
			return hid, true
		}
	}
	return "", false
}

// Handoff copies a path into <HandoffDir>/<to_host>/<id>/ and messages the
// target with the destination. UNAVAILABLE when the shared tree is absent.
// to_host is resolved first (see peer), while directory naming uses the
// controller short HID so quota and paths align, and an unknown host
// is refused before anything is copied.
func (m *Mesh) Handoff(ctx context.Context, toHost, toSession, path, note string) (map[string]any, error) {
	requested := toHost
	toHost, _, err := m.peer(ctx, toHost)
	if err != nil {
		return nil, err
	}
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	// Preflight: copy into st.shared only on a fresh "OK" from the JuiceFS
	// health timer, under the same rule fleet-host-probe uses for the st label.
	// No verdict file means no verdict: refuse, never assume the mount is fine.
	hsrc := m.SharedHealth
	if hsrc == nil {
		hsrc = probe.RealSource{}
	}
	sid, sname := m.selfIdentity()
	if ok, detail := probe.SharedHealth(hsrc, now()); !ok {
		if m.Journal != nil {
			m.Journal(HandoffRefusalLine(m.Cfg.Host, sid, toHost, toSession, detail))
		}
		return map[string]any{
			"verdict": "REFUSED",
			"reason": "fail-closed, not an outage: the st.shared health gate refused (" + detail + "). " + probe.JuiceFSHealthPath +
				" is written by the juicefs-health timer (fleet-storage-obs); until it is installed and reporting OK on this host, every handoff is refused by design",
			"health": detail,
		}, nil
	}
	root := m.HandoffDir
	if root == "" {
		root = "/shared/handoff"
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return map[string]any{"verdict": "UNAVAILABLE", "reason": root + " is not a directory on this host; st.shared (/shared, JuiceFS over Garage) is owned by fleet-storage-obs and is not provisioned yet", "handoff_dir": root}, nil
	}
	src, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(src); err != nil {
		return nil, fmt.Errorf("source: %v", err)
	}
	id := now().UTC().Format("20060102T150405Z") + "-" + sanitize(m.Cfg.Host) + "-" + sanitize(filepath.Base(src))
	targetHID, ok := m.controllerHID(ctx, requested)
	if !ok {
		if hid, ok2 := m.controllerHID(ctx, toHost); ok2 {
			targetHID = hid
		} else {
			targetHID = ShortHID(requested)
			if targetHID == requested {
				targetHID = ShortHID(toHost)
			}
		}
	}
	targetHID = ShortHID(targetHID)
	dest := filepath.Join(root, sanitize(targetHID), id)
	// Reserve the handoff atomically before copying any source entry. An
	// existing same-second destination must never be merged or overwritten.
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return nil, fmt.Errorf("reserve handoff parent: %v", err)
	}
	if err := os.Mkdir(dest, 0o755); err != nil {
		return nil, fmt.Errorf("reserve handoff: %v", err)
	}
	files, bytes, err := copyTree(src, filepath.Join(dest, filepath.Base(src)))
	if err != nil {
		return nil, fmt.Errorf("copy: %v", err)
	}
	out := map[string]any{"verdict": "COPIED", "dest": dest, "files": files, "bytes": bytes, "to": toHost + "/" + toSession}
	if requested != toHost {
		out["to_requested"] = requested + "/" + toSession
	}
	body := fmt.Sprintf("fleet_handoff from %s/%s: %s is at %s (%d files, %d bytes).", m.Cfg.Host, sname, filepath.Base(src), dest, files, bytes)
	if note != "" {
		body += "\n" + note
	}
	sent, serr := m.SendMessage(ctx, toHost+"/"+toSession, body, "")
	if serr != nil {
		out["message"] = map[string]any{"error": serr.Error()}
	} else {
		out["message"] = sent
	}
	return out, nil
}

func sanitize(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

// copyTree copies a file or directory. Symlinks are recreated, never followed.
func copyTree(src, dst string) (files int, bytes int64, err error) {
	err = filepath.WalkDir(src, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			return os.Symlink(link, target)
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case info.Mode().IsRegular():
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
			if err != nil {
				return err
			}
			n, err := io.Copy(out, in)
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			files++
			bytes += n
			return err
		default:
			return nil // sockets, devices: skipped
		}
	})
	return files, bytes, err
}

// Run is fleet_run: POST the request to the FCP controller's /v1/run
// (schema fleet.run.v1) and return its
// fleet.placement.v1 document verbatim under "placement". The holder is this
// host and session; the controller whois-authenticates the source address, so
// no credential travels. UNAVAILABLE when fcp_url is unset; a non-2xx answer is
// REFUSED with the controller's own document (409 lists every host's rejection
// reasons), never a fake placement. dry_run:true exercises the path end to end
// without executing anything (200, state CANCELLED).
func (m *Mesh) Run(ctx context.Context, req json.RawMessage) (map[string]any, error) {
	if m.Cfg.FCPURL == "" {
		return map[string]any{"verdict": "UNAVAILABLE", "request": req, "reason": "fcp_url is not set in the relay config; the FCP job API (POST /v1/run, fleet.run.v1) is owned by fleet-controller on node-1:8080"}, nil
	}
	var a struct {
		Kind             string              `json:"kind"`
		Cmd              json.RawMessage     `json:"cmd"`
		Cwd              string              `json:"cwd"`
		Profile          string              `json:"profile"`
		Classes          json.RawMessage     `json:"classes"`
		Forbid           json.RawMessage     `json:"forbid"`
		Preemptible      *bool               `json:"preemptible"`
		LockRepo         string              `json:"lock_repo"`
		Scope            []string            `json:"scope"`
		ArtifactURL      *string             `json:"artifact_url"`
		SpendBinding     *accounting.Binding `json:"spend_binding"`
		DurationEstimate string              `json:"duration_estimate"`
		MemoryMaxBytes   int64               `json:"memory_max_bytes"`
		MemoryHighBytes  int64               `json:"memory_high_bytes"`
		TasksMax         int64               `json:"tasks_max"`
		BudgetUSD        float64             `json:"budget_usd"`
		Env              map[string]string   `json:"env"`
		PreferHID        string              `json:"prefer_hid"`
		DryRun           bool                `json:"dry_run"`
		MaxRuntimeS      int64               `json:"max_runtime_s"`
	}
	if err := json.Unmarshal(req, &a); err != nil {
		return nil, fmt.Errorf("arguments: %w", err)
	}
	cmd, err := runCmd(a.Cmd)
	if err != nil {
		return nil, err
	}
	classes, classLock, err := parseRunClasses(a.Classes, true)
	if err != nil {
		return nil, err
	}
	forbid, _, err := parseRunClasses(a.Forbid, false)
	if err != nil {
		return nil, err
	}
	lockRepo := strings.TrimSpace(a.LockRepo)
	if classLock != "" {
		if lockRepo != "" && lockRepo != classLock {
			return nil, fmt.Errorf("lock_repo %q conflicts with lock:repo:%s in classes", lockRepo, classLock)
		}
		lockRepo = classLock
	}
	if a.Kind == "" {
		a.Kind = "job"
	}
	if a.Kind != "job" && a.Kind != "agent" {
		return nil, errors.New(`kind must be "job" or "agent"`)
	}
	if a.SpendBinding != nil {
		if err := a.SpendBinding.Validate(); err != nil {
			return nil, err
		}
	}
	if err := accounting.ValidateArtifactURL(a.ArtifactURL); err != nil {
		return nil, err
	}
	for k, v := range a.Env {
		if opaqueToken(v) {
			return nil, fmt.Errorf("env %s: opaque token-shaped value; pass an op:// reference instead (the FCP agent refuses credential values too)", k)
		}
	}
	sid, _ := m.selfIdentity()
	body := map[string]any{"schema": "fleet.run.v1", "kind": a.Kind, "cmd": cmd, "holder": m.Cfg.Host + "/" + sid, "dry_run": a.DryRun}
	if a.Profile != "" {
		body["profile"] = a.Profile
	}
	if len(classes) > 0 {
		body["classes"] = classes
	}
	if len(forbid) > 0 {
		body["forbid"] = forbid
	}
	if a.Preemptible != nil {
		body["preemptible"] = *a.Preemptible
	}
	if lockRepo != "" {
		body["lock_repo"] = lockRepo
	}
	if len(a.Scope) > 0 {
		body["scope"] = a.Scope // the controller validates and normalises
	}
	if a.ArtifactURL != nil {
		body["artifact_url"] = *a.ArtifactURL
	}
	if a.SpendBinding != nil {
		body["spend_binding"] = a.SpendBinding
	}
	if a.Cwd != "" {
		body["cwd"] = a.Cwd
	}
	if a.DurationEstimate != "" {
		body["duration_estimate"] = a.DurationEstimate
	}
	if a.MemoryMaxBytes > 0 {
		body["memory_max_bytes"] = a.MemoryMaxBytes
	}
	if a.MemoryHighBytes > 0 {
		body["memory_high_bytes"] = a.MemoryHighBytes
	}
	if a.TasksMax > 0 {
		body["tasks_max"] = a.TasksMax
	}
	if a.MaxRuntimeS != 0 {
		body["max_runtime_s"] = a.MaxRuntimeS // the controller checks range and kind
	}
	if a.BudgetUSD > 0 {
		body["budget_usd"] = a.BudgetUSD
	}
	if len(a.Env) > 0 {
		body["env"] = a.Env
	}
	if a.PreferHID != "" {
		body["prefer_hid"] = a.PreferHID
	}
	b, _ := json.Marshal(body)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(m.Cfg.FCPURL, "/")+"/v1/run", strings.NewReader(string(b)))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := m.client().Do(hreq)
	if err != nil {
		return map[string]any{"verdict": "UNKNOWN", "reason": "fcp unreachable: " + err.Error(), "fcp_url": m.Cfg.FCPURL, "request": body}, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var placement map[string]any
	if json.Unmarshal(raw, &placement) != nil {
		placement = map[string]any{"non_json_body": strings.TrimSpace(string(raw))}
	}
	out := map[string]any{"http_status": resp.StatusCode, "placement": placement, "request": body}
	state, _ := placement["state"].(string)
	switch resp.StatusCode {
	case 200, 201, 202:
		out["verdict"] = "PLACED"
		if state != "" {
			out["verdict"] = state // RUNNING | START_UNKNOWN | CANCELLED (dry run) | FAILED
		}
		if att, ok := placement["attach"].(string); ok && att != "" {
			out["attach"] = att
		} else if h, ok := placement["attach_hint"].(string); ok && h != "" {
			if hid, ok := placement["hid"].(string); ok && hid != "" {
				out["attach"] = "ssh -t " + hid + " " + h
			}
		}
	default:
		reason := fmt.Sprintf("fcp answered %d", resp.StatusCode)
		if state != "" {
			reason += " state " + state
		}
		why, rejections, short := runRefusal(placement)
		if why != "" {
			reason += ": " + why
		}
		if len(rejections) > 0 {
			out["rejections"] = rejections
			reason += " (" + strings.Join(short, "; ") + ")"
		}
		out["verdict"], out["reason"] = "REFUSED", reason
	}
	return out, nil
}

// runRefusal lifts the controller's own words out of a refused
// fleet.placement.v1 document, so the calling agent reads the cause in
// "reason" and not only "fcp answered 409": the top-level reason (or
// decision.reason) and one "hid: cause: reasons" line per ineligible candidate.
// The text is the controller's, verbatim, joined but not reworded; for an S6
// waiver refusal it carries the receipt's mismatch and unknown counts.
// The full document stays under "placement".
//
// It returns the rejection lines twice: rejections, always "hid: cause:
// reasons", and short, the form joined into reason. short drops "cause: " when
// the first reason already starts with the cause word, since the controller's
// reasons often do ("excluded: workstation-beta ...", "state unverified"), which read
// "excluded: excluded: ..." when both were printed (fleet-controller).
func runRefusal(placement map[string]any) (string, []string, []string) {
	why, _ := placement["reason"].(string)
	dec, _ := placement["decision"].(map[string]any)
	if why == "" && dec != nil {
		why, _ = dec["reason"].(string)
	}
	cands, _ := dec["candidates"].([]any)
	var out, short []string
	for i, c := range cands {
		if len(out) == maxRunRejections {
			more := fmt.Sprintf("+%d more candidate(s) in placement.decision.candidates", len(cands)-i)
			out, short = append(out, more), append(short, more)
			break
		}
		cm, _ := c.(map[string]any)
		if cm == nil {
			continue
		}
		if el, _ := cm["eligible"].(bool); el {
			continue
		}
		hid, _ := cm["hid"].(string)
		if hid == "" {
			hid = "?"
		}
		cause, _ := cm["cause"].(string)
		var rs []string
		if arr, ok := cm["reasons"].([]any); ok {
			for _, r := range arr {
				if s, ok := r.(string); ok && s != "" {
					rs = append(rs, s)
				}
			}
		}
		line, sline := hid, hid
		if cause != "" {
			line += ": " + cause
			if len(rs) == 0 || !startsWithWord(rs[0], cause) {
				sline += ": " + cause
			}
		}
		if len(rs) > 0 {
			line += ": " + strings.Join(rs, ", ")
			sline += ": " + strings.Join(rs, ", ")
		}
		out, short = append(out, line), append(short, sline)
	}
	return strings.TrimSpace(why), out, short
}

// startsWithWord reports whether s begins with word as a whole word: "state
// unverified" and "excluded: x" start with "state" and "excluded"; "stateless"
// does not start with "state".
func startsWithWord(s, word string) bool {
	if !strings.HasPrefix(s, word) {
		return false
	}
	if len(s) == len(word) {
		return true
	}
	c := s[len(word)]
	return !(c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z')
}

// maxRunRejections bounds the per-host lines lifted into reason; the full
// candidate list is always in placement.decision.candidates.
const maxRunRejections = 20

// runCmd accepts cmd as an argv array or one string (wrapped as bash -lc).
func runCmd(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("cmd is required")
	}
	var argv []string
	if err := json.Unmarshal(raw, &argv); err == nil {
		if len(argv) == 0 {
			return nil, errors.New("cmd must not be empty")
		}
		return argv, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || strings.TrimSpace(s) == "" {
		return nil, errors.New("cmd must be a non-empty string or an argv array")
	}
	return []string{"bash", "-lc", s}, nil
}

// runClasses accepts classes as the fleet.run.v1 object ({"cpu":"perf"}) or as
// the dotted class names from the standard (["cpu.perf","st.local","st.home",
// "gpu.cuda:>=10"]); st values join with commas.
func runClasses(raw json.RawMessage) (map[string]string, error) {
	out, _, err := parseRunClasses(raw, false)
	return out, err
}

func parseRunClasses(raw json.RawMessage, allowLock bool) (map[string]string, string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, "", nil
	}
	var obj map[string]string
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj, "", nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, "", errors.New("classes must be an object of axis->value or a list like [\"cpu.perf\",\"host.alwayson\"]")
	}
	out := map[string]string{}
	var lockRepo string
	for _, c := range list {
		if allowLock && strings.HasPrefix(c, "lock:repo:") {
			repo := strings.TrimSpace(strings.TrimPrefix(c, "lock:repo:"))
			if repo == "" {
				return nil, "", fmt.Errorf("class %q: empty repo lock", c)
			}
			if lockRepo != "" && lockRepo != repo {
				return nil, "", fmt.Errorf("class %q: lock:repo already set to %s", c, lockRepo)
			}
			lockRepo = repo
			continue
		}
		axis, val, ok := strings.Cut(c, ".")
		if !ok || axis == "" || val == "" {
			return nil, "", fmt.Errorf("class %q: want <axis>.<value>", c)
		}
		switch axis {
		case "cpu", "mem", "gpu", "host", "net", "st":
		default:
			return nil, "", fmt.Errorf("class %q: unknown axis %s", c, axis)
		}
		if prev, dup := out[axis]; dup {
			if axis != "st" {
				return nil, "", fmt.Errorf("class %q: axis %s already set to %s", c, axis, prev)
			}
			out[axis] = prev + "," + val
			continue
		}
		out[axis] = val
	}
	return out, lockRepo, nil
}

// opaqueToken is a coarse screen so a secret value never crosses the mesh in
// an argument: a long run of token characters with no spaces or path
// separators. op:// references pass; the FCP agent applies its own stricter
// credential-shape refusal on receipt.
func opaqueToken(v string) bool {
	if strings.HasPrefix(v, "op://") || len(v) < 32 {
		return false
	}
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '+', r == '/', r == '=', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// Tools returns the six fleet-mesh tools bound to m.
func (m *Mesh) Tools() []Tool {
	ro := &Annotations{ReadOnlyHint: true, IdempotentHint: true}
	rw := &Annotations{ReadOnlyHint: false, IdempotentHint: false}
	return append([]Tool{
		{
			Name: "fleet_list_agents", Description: "List live Claude, Codex, AGY and Cline sessions on fleet hosts (via each host's fleet-mesh relay over Tailscale). Rows carry host, session_id, name, tool, status, inbox, inbound (the receiver's crossSessionInbound: accept, hold, refuse or unknown, with inbound_source and inbound_reason) and the address <host>/<session_id> that fleet_send_message takes.", InputSchema: json.RawMessage(`{"type":"object","properties":{"host":{"type":"string","description":"one host name; default every configured peer"}},"additionalProperties":false}`), Annotations: ro,
			Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					Host string `json:"host"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, err
				}
				return m.ListAgents(ctx, a.Host)
			},
		},
		{
			Name: "fleet_send_message", Description: "Send a plain-text message to a session on another fleet host through its relay. Claude may use its native inbox; all supported providers can use the durable pull inbox. ACCEPTED means stored, QUEUED means native queue acceptance; neither proves observation, acknowledgment, reply or task completion. No terminal injection.", InputSchema: json.RawMessage(`{"type":"object","required":["to","body"],"properties":{"to":{"type":"string","description":"<host>/<session_id or exact name>"},"body":{"type":"string","description":"message text, max 4000 chars"},"require_reply":{"type":"boolean","description":"Require exact native sender and recipient mailboxes before storage"},"from_name":{"type":"string","description":"override the sender display name"}},"additionalProperties":false}`), Annotations: rw,
			Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
				var b struct {
					To           string `json:"to"`
					Body         string `json:"body"`
					FromName     string `json:"from_name"`
					RequireReply bool   `json:"require_reply"`
				}
				if err := json.Unmarshal(args, &b); err != nil {
					return nil, err
				}
				return m.sendMessage(ctx, b.To, b.Body, b.FromName, b.RequireReply)
			},
		},
		{
			Name: "fleet_send_request", Description: "Send a request to an exact session after confirming a return mailbox for the native sender and a receiving mailbox for the target. ACCEPTED records storage. Read the correlated reply separately.", InputSchema: json.RawMessage(`{"type":"object","required":["to","body"],"properties":{"to":{"type":"string","description":"<host>/<exact session ID>"},"body":{"type":"string","minLength":1,"description":"request text"},"from_name":{"type":"string","description":"override the sender display name"}},"additionalProperties":false}`), Annotations: rw,
			Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					To       string `json:"to"`
					Body     string `json:"body"`
					FromName string `json:"from_name"`
				}
				if err := decodeMailboxArgs(args, &a); err != nil {
					return nil, err
				}
				if a.Body == "" {
					return nil, errors.New("request body is required")
				}
				return m.SendRequiringReply(ctx, a.To, a.Body, a.FromName)
			},
		},
		{
			Name: "fleet_attach_hint", Description: "Return the `ssh -t <host> tmux [-L socket] attach -t <session>` line for a session on a fleet host.", InputSchema: json.RawMessage(`{"type":"object","required":["host","session"],"properties":{"host":{"type":"string"},"session":{"type":"string","description":"session_id or exact name"}},"additionalProperties":false}`), Annotations: ro,
			Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					Host    string `json:"host"`
					Session string `json:"session"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, err
				}
				return m.AttachHint(ctx, a.Host, a.Session)
			},
		},
		{
			Name: "fleet_handoff", Description: "Copy a file or directory into the shared handoff tree (/shared/handoff/<to_host>/<id>/) and message the target session with the destination. UNAVAILABLE until st.shared is provisioned on this host.", InputSchema: json.RawMessage(`{"type":"object","required":["to","path"],"properties":{"to":{"type":"string","description":"<host>/<session_id or name>"},"path":{"type":"string","description":"local file or directory"},"note":{"type":"string","description":"text appended to the handoff message"}},"additionalProperties":false}`), Annotations: rw,
			Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					To   string `json:"to"`
					Path string `json:"path"`
					Note string `json:"note"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, err
				}
				host, sess, ok := strings.Cut(a.To, "/")
				if !ok {
					return nil, errors.New("to must be <host>/<session>")
				}
				return m.Handoff(ctx, host, sess, a.Path, a.Note)
			},
		},
		{
			Name: "fleet_run", Description: "Dispatch a job or agent to the fleet control plane by resource class (POST /v1/run, schema fleet.run.v1). Returns the controller's fleet.placement.v1 document: RUNNING (201), START_UNKNOWN (202), CANCELLED for dry_run (200), REFUSED with the per-host rejection reasons (409/422/400/403/503). UNAVAILABLE when fcp_url is unset. The holder is this host and session; nothing is executed by the mesh.", InputSchema: json.RawMessage(`{"type":"object","required":["cmd"],"properties":{"cmd":{"description":"argv array, or one string run as bash -lc","oneOf":[{"type":"string"},{"type":"array","items":{"type":"string"},"minItems":1}]},"kind":{"type":"string","enum":["job","agent"],"default":"job"},"profile":{"type":"string","description":"workload profile (interactive, marathon, codex-loop, gate, inference, preprocess)"},"classes":{"description":"fleet.run.v1 object {cpu,mem,gpu,host,net,st} or dotted names like [\"cpu.perf\",\"host.alwayson\",\"st.local\",\"lock:repo:example-repo\"]","oneOf":[{"type":"object","additionalProperties":{"type":"string"}},{"type":"array","items":{"type":"string"}}]},"forbid":{"description":"forbidden classes by axis object or dotted names like [\"net.relay\",\"cpu.low\"]","oneOf":[{"type":"object","additionalProperties":{"type":"string"}},{"type":"array","items":{"type":"string"}}]},"preemptible":{"type":"boolean"},"lock_repo":{"type":"string","description":"repo gate lock name (lock:repo:<name>)"},"scope":{"type":"array","items":{"type":"string"},"maxItems":32,"description":"write-scope claim: paths this work will write; an overlap with another holder's live claim is refused naming the holding placement"},"max_runtime_s":{"type":"integer","minimum":60,"maximum":45000,"description":"job only: declared runtime ceiling in seconds; the agent stops the scope at it, and the job may be placed before a maintenance window it ends ahead of"},"artifact_url":{"type":"string","description":"unsigned https:// or s3:// artifact URL"},"spend_binding":{"type":"object","required":["provider","account_slot","session_id"],"properties":{"provider":{"type":"string","enum":["claude","codex-1","codex-2"]},"account_slot":{"type":"string"},"session_id":{"type":"string"}},"additionalProperties":false},"cwd":{"type":"string"},"duration_estimate":{"type":"string","description":"Go duration, e.g. 4h"},"memory_max_bytes":{"type":"integer"},"memory_high_bytes":{"type":"integer"},"tasks_max":{"type":"integer"},"budget_usd":{"type":"number"},"env":{"type":"object","additionalProperties":{"type":"string"},"description":"op:// references allowed; token-shaped values are refused"},"prefer_hid":{"type":"string"},"dry_run":{"type":"boolean","description":"exercise placement without executing (controller answers 200, state CANCELLED)"}},"additionalProperties":false}`), Annotations: rw,
			Handler: func(ctx context.Context, args json.RawMessage) (any, error) { return m.Run(ctx, args) },
		},
		{
			Name: "fleet_relay_status", Description: "Read configured fleet-mesh relays (peers plus itself). CONVERGED/DRIFT/UNKNOWN judge running build revisions only, never all-provider message success. Rows include revision, reachability, session counts, inbound census, publication counters, typed publication and redacted scan health when supported, and this host's /v1/sessions HTTP code. Publication distinguishes unconfigured, never_attempted, success, stale source, refused, failed and unknown. Missing health fields on older relays stay unknown; HTTP200 does not establish enrolled identity, consumed request or reply. Three GETs per host, no ssh, nothing sent to a session. Runtime source and deployment proof remain separate.", InputSchema: json.RawMessage(`{"type":"object","properties":{"host":{"type":"string","description":"one host name; default every configured peer plus this host"}},"additionalProperties":false}`), Annotations: ro,
			Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					Host string `json:"host"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, err
				}
				return m.RelayStatus(ctx, a.Host), nil
			},
		},
	}, m.mailboxTools()...)
}
