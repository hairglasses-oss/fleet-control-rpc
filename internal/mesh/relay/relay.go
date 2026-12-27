package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/tsauth"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/wire"
)

type Inbound struct {
	RequireReply  bool   `json:"-"`
	CorrelationID string `json:"correlation_id,omitempty"`
	FromHost      string `json:"from_host"`
	FromSession   string `json:"from_session"`
	FromName      string `json:"from_name"`
	Body          string `json:"body"`
	MsgID         string `json:"msg_id,omitempty"`
}

type Result struct {
	Stage         string             `json:"stage,omitempty"`
	ReceiverHost  string             `json:"receiver_host,omitempty"`
	Target        string             `json:"target,omitempty"`
	TargetWorker  string             `json:"target_worker,omitempty"`
	Discovery     *DiscoverySnapshot `json:"discovery,omitempty"`
	ReceivedAt    time.Time          `json:"received_at"`
	CorrelationID string             `json:"correlation_id,omitempty"`
	Delivery      string             `json:"delivery"`
	Reply         string             `json:"reply"`
	Verdict       string             `json:"verdict"`
	Reason        string             `json:"reason"`
	MsgID         string             `json:"msg_id,omitempty"`
	ToSession     string             `json:"to_session,omitempty"`
	ToName        string             `json:"to_name,omitempty"`
	FromAs        string             `json:"from_as,omitempty"`
	ReplyTo       string             `json:"reply_to,omitempty"`
	RetryAfterS   int                `json:"retry_after_s,omitempty"`
}

type Relay struct {
	bindingProc discover.Proc
	mailbox     *mailboxStore
	cfg         Config
	policy      tsauth.Policy
	whois       tsauth.Whois
	limits      *Limits
	log         *slog.Logger
	client      *http.Client
	start       time.Time
	peers       *PeerResolver

	mu           sync.RWMutex
	generation   uint64
	report       discover.Report
	locals       []discover.Local
	bySock       map[string]discover.Local
	replies      map[string]*replySock
	statuses     map[string]StatusEvent
	disc         func(context.Context) (discover.Report, []discover.Local)
	deliver      func(context.Context, string, []byte, time.Duration) (wire.Verdict, string, []byte)
	workerBridge func(context.Context, string, string, string, string) error
	agyWakeCLI   func(context.Context, string, string, string) error
	outboxDir    string
	tmux         Tmux
	tmuxq        tmuxQueue

	inboundSig  string
	inboundSeen bool
	inboundRisk func(line string)

	metrics relayMetrics
}

func (r *Relay) OnInboundRisk(fn func(line string)) {
	r.mu.Lock()
	r.inboundRisk = fn
	r.mu.Unlock()
}

func (r *Relay) noteInboundCensus(rep discover.Report) {
	c := discover.CensusInbound(rep.Sessions)
	sig := c.Signature()
	r.mu.Lock()
	changed := !r.inboundSeen || sig != r.inboundSig
	r.inboundSig, r.inboundSeen = sig, true
	sink := r.inboundRisk
	r.mu.Unlock()
	if !changed {
		return
	}
	const maxNamed = 12
	named := make([]string, 0, len(c.AtRisk))
	for i, k := range c.AtRisk {
		if i == maxNamed {
			named = append(named, fmt.Sprintf("+%d more", len(c.AtRisk)-maxNamed))
			break
		}
		named = append(named, k.Name+"="+k.Inbound+":"+k.Source)
	}
	attrs := []any{"event", "inbound_census", "host", r.cfg.Host, "want", c.Want, "claude_uds", c.Claude, "accept", c.Accept, "hold", c.Hold, "refuse", c.Refuse, "unknown", c.Unknown, "at_risk", named}
	if c.OK() {
		r.log.Info("inbound_census", attrs...)
		return
	}
	r.log.Warn("inbound_census", attrs...)
	if sink != nil {
		if b, err := json.Marshal(map[string]any{"event": "inbound_census", "host": r.cfg.Host, "want": c.Want, "claude_uds": c.Claude, "accept": c.Accept, "hold": c.Hold, "refuse": c.Refuse, "unknown": c.Unknown, "at_risk": named}); err == nil {
			sink(string(b))
		}
	}
}

type StatusEvent struct {
	Status    string    `json:"status"`
	Reason    string    `json:"reason"`
	OrigMsgID string    `json:"orig_msg_id"`
	From      string    `json:"from"`
	At        time.Time `json:"at"`
}

func New(cfg Config, whois tsauth.Whois, log *slog.Logger) (*Relay, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if whois == nil {
		whois = tsauth.CLIWhois(cfg.TailscaleBin)
	}
	if log == nil {
		log = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	r := &Relay{
		cfg:         cfg,
		bindingProc: discover.Proc{Root: "/proc"},
		policy:      tsauth.Policy{AllowTags: cfg.AllowTags, AllowNodes: cfg.AllowNodes, TeammateTags: cfg.TeammateTags, TeammateNodes: cfg.TeammateNodes, DevLoopback: cfg.DevLoopback},
		whois:       whois,
		limits:      NewLimits(10*time.Second, 50, time.Second),
		log:         log,
		client:      &http.Client{Timeout: 10 * time.Second},
		start:       time.Now(),
		bySock:      map[string]discover.Local{},
		replies:     map[string]*replySock{},
		statuses:    map[string]StatusEvent{},
		deliver:     wire.Deliver,
		tmux:        CLITmux{Bin: cfg.TmuxBin},
	}
	var mailboxErr error
	r.mailbox, mailboxErr = openMailbox(cfg.MailboxPath)
	if mailboxErr != nil {
		return nil, mailboxErr
	}
	r.peers = NewPeerResolver(cfg, r.client)
	r.disc = func(ctx context.Context) (discover.Report, []discover.Local) {
		return discover.Run(ctx, discover.Options{Host: cfg.Host, RegistryDir: cfg.RegistryDir, ProviderBindings: cfg.ProviderBindings})
	}
	return r, nil
}

func (r *Relay) Rescan(ctx context.Context) discover.Report {
	rep, locals := r.disc(ctx)
	by := make(map[string]discover.Local, len(locals))
	for _, l := range locals {
		if l.SocketPath != "" {
			by[l.SocketPath] = l
		}
	}
	r.mu.Lock()
	r.generation++
	r.report, r.locals, r.bySock = rep, locals, by
	r.mu.Unlock()
	r.noteInboundCensus(rep)
	return rep
}

func (r *Relay) Report() discover.Report {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.report
}

func (r *Relay) Resolve(target string) (discover.Local, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var hits []discover.Local
	for _, l := range r.locals {
		if l.SessionID == target {
			return l, ""
		}
	}
	for _, l := range r.locals {
		if l.Name == target {
			hits = append(hits, l)
		}
	}
	switch len(hits) {
	case 0:
		return discover.Local{}, "NO_SESSION"
	case 1:
		return hits[0], ""
	default:
		return discover.Local{}, "AMBIGUOUS"
	}
}

func (r *Relay) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/mailbox/{session}/ready", r.mailboxReadyHandler)
	mux.HandleFunc("GET /v1/mailbox/{session}", r.mailboxHandler)
	mux.HandleFunc("POST /v1/mailbox/{session}/{action}", r.mailboxHandler)
	mux.HandleFunc("GET /v1/capabilities", func(w http.ResponseWriter, req *http.Request) {
		d := r.policy.Authenticate(req.Context(), r.whois, req.RemoteAddr)
		if !d.Allowed {
			writeJSON(w, 403, Result{Verdict: "DENIED", Reason: d.Reason})
			return
		}
		writeJSON(w, 200, Capabilities())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		rep := r.Report()
		now := time.Now()
		pub := r.PublicationHealth(now)
		scan := DiagnoseScan(rep, now, time.Duration(pub.StaleAfterS)*time.Second)
		writeJSON(w, 200, map[string]any{"host": r.cfg.Host, "sessions": len(rep.Sessions), "observed_at": rep.ObservedAt, "uptime_s": int(now.Sub(r.start).Seconds()), "publication": pub, "scan": scan})
	})
	mux.HandleFunc("GET /v1/sessions", func(w http.ResponseWriter, req *http.Request) {
		d := r.policy.Authenticate(req.Context(), r.whois, req.RemoteAddr)
		r.logAuth("sessions", d)
		if !d.Allowed {
			writeJSON(w, 403, Result{Verdict: "DENIED", Reason: d.Reason})
			return
		}
		writeJSON(w, 200, r.sessionSnapshot())
	})
	mux.HandleFunc("GET /v1/status/{msg_id}", func(w http.ResponseWriter, req *http.Request) {
		d := r.policy.Authenticate(req.Context(), r.whois, req.RemoteAddr)
		r.logAuth("status", d)
		if !d.Allowed {
			writeJSON(w, 403, Result{Verdict: "DENIED", Reason: d.Reason})
			return
		}
		r.mu.RLock()
		ev, ok := r.statuses[req.PathValue("msg_id")]
		r.mu.RUnlock()
		if !ok {
			writeJSON(w, 404, map[string]string{"status": "none", "reason": "no peer_message_status frame received for that msg_id (QUEUED stays the ceiling)"})
			return
		}
		writeJSON(w, 200, ev)
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_ = r.WriteMetrics(w, time.Now())
	})
	mux.HandleFunc("POST /v1/inbox/{target}/require-reply", r.handleInbox)
	mux.HandleFunc("POST /v1/inbox/{target}", r.handleInbox)
	return mux
}

func (r *Relay) answerInbox(w http.ResponseWriter, code int, res Result) {
	r.metrics.countMessage(res.Verdict)
	writeJSON(w, code, res)
}

func (r *Relay) handleInbox(w http.ResponseWriter, req *http.Request) {
	d := r.policy.Authenticate(req.Context(), r.whois, req.RemoteAddr)
	r.logAuth("inbox", d)
	if !d.Allowed {
		r.answerInbox(w, 403, Result{Verdict: "DENIED", Reason: d.Reason})
		return
	}
	var in Inbound
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 1<<20))
	if err != nil {
		r.answerInbox(w, 413, Result{Verdict: "INVALID", Reason: "body too large or unreadable"})
		return
	}
	if err := json.Unmarshal(body, &in); err != nil {
		r.answerInbox(w, 400, Result{Verdict: "INVALID", Reason: "body is not Inbound JSON: " + err.Error()})
		return
	}
	if in.FromHost == "" || (d.Ident.Node != "localhost" && !strings.EqualFold(in.FromHost, d.Ident.Node)) {
		r.answerInbox(w, 403, Result{Verdict: "DENIED", Reason: fmt.Sprintf("from_host %q is not the authenticated node %q", in.FromHost, d.Ident.Node)})
		return
	}
	nodeKey := NodeKey(d.Ident.NodeID, d.Ident.Node)
	if nodeKey == "" {
		r.answerInbox(w, 403, Result{Verdict: "DENIED", Reason: "authenticated identity has no node id or name to rate-limit on"})
		return
	}
	in.RequireReply = req.Pattern == "POST /v1/inbox/{target}/require-reply"
	res, code := r.DeliverAs(req.Context(), req.PathValue("target"), in, nodeKey)
	if code == 429 {
		if res.RetryAfterS < 1 {
			res.RetryAfterS = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(res.RetryAfterS))
	}
	r.answerInbox(w, code, res)
}

func (r *Relay) Deliver(ctx context.Context, target string, in Inbound) (Result, int) {
	return r.DeliverAs(ctx, target, in, "host:"+strings.ToLower(in.FromHost))
}

func (r *Relay) DeliverAs(ctx context.Context, target string, in Inbound, nodeKey string) (Result, int) {
	fromAs := in.FromHost + "/" + in.FromName
	if in.FromName == "" {
		fromAs = in.FromHost + "/" + in.FromSession
	}
	if wire.ValidateName(fromAs) != nil && in.FromName != "" {
		if safe := wire.SafeName(in.FromName, 79-len(in.FromHost)); safe != "" {
			fromAs = in.FromHost + "/" + safe
		} else {
			fromAs = in.FromHost + "/" + in.FromSession
		}
	}
	if err := wire.ValidateName(fromAs); err != nil {
		return Result{Verdict: "INVALID", Reason: err.Error()}, 422
	}
	if err := wire.CheckText(in.Body, r.cfg.MaxChars); err != nil {
		return Result{Verdict: "INVALID", Reason: err.Error()}, 422
	}
	if ok, wait := r.limits.Take(nodeKey, in.FromSession); !ok {
		return Result{Verdict: "RATE_LIMITED", Reason: "node or session burst exhausted (" + r.limits.Describe() + ")", RetryAfterS: int(math.Ceil(wait.Seconds()))}, 429
	}
	return r.Send(ctx, target, in, fromAs)
}

func (r *Relay) Send(ctx context.Context, target string, in Inbound, fromAs string) (result Result, code int) {
	received := time.Now().UTC()
	var snapshot *DiscoverySnapshot
	stage := "resolve"
	defer func() {
		result.Stage = stage
		result.ReceiverHost, result.Target, result.Discovery = r.cfg.Host, target, snapshot
		result.ReceivedAt = received
		result.CorrelationID = in.CorrelationID
		if result.CorrelationID == "" {
			result.CorrelationID = in.MsgID
		}
		result.Delivery = "unknown"
		if stage == "resolve" {
			result.Delivery = "not_attempted"
		}
		result.Reply = "not_observed"
	}()
	if strictIntakePaused && in.RequireReply {
		return Result{Verdict: "REFUSED", Reason: strictPauseReason}, http.StatusConflict
	}
	if len(in.FromName) > 256 || len(in.FromSession) > 128 || len(in.MsgID) > 128 || len(in.CorrelationID) > 128 {
		return Result{Verdict: "INVALID", Reason: "message identity fields exceed bounds"}, 422
	}
	for _, id := range []string{in.FromSession, in.MsgID, in.CorrelationID} {
		if id != "" && wire.ValidateName(id) != nil {
			return Result{Verdict: "INVALID", Reason: "invalid message identity"}, 422
		}
	}
	loc, why, observed := r.resolveTarget(target)
	snapshot = &observed
	if why == "HAZARD5" {
		return Result{Verdict: "REFUSED", Reason: "hazard_5_banned_cid_refused"}, 403
	}
	if why == "UNKNOWN" {
		return Result{Verdict: "UNKNOWN", Reason: "target resolution is not established by the discovery snapshot; not dialed; no automatic retry"}, 503
	}
	if why == "NO_SESSION" {
		return Result{Verdict: "NO_SESSION", Reason: "no local session with that session_id or name as of " + observed.ObservedAt.UTC().Format(time.RFC3339Nano)}, 404
	}
	if why == "AMBIGUOUS" {
		return Result{Verdict: "AMBIGUOUS", Reason: "several local records match the target; no unique session_id or exact name; not dialed"}, 409
	}
	if in.RequireReply {
		if in.FromSession == "" || in.MsgID == "" || in.CorrelationID == "" {
			return Result{Verdict: "INVALID", Reason: "reply route requires sender, message and correlation IDs"}, 422
		}
		if !r.sourceQualifiedForVerified(in) {
			return Result{Verdict: "REFUSED", Reason: "sender_reply_route_unavailable"}, 409
		}
		if !r.replyMailboxReady(loc, target) {
			return Result{Verdict: "REFUSED", Reason: "receiver_reply_route_unavailable"}, 409
		}
		stage = "store"
		return r.acceptMailbox(ctx, loc, in, fromAs)
	}
	stage = "dispatch"
	if (loc.MailboxEnabled || (loc.Tool == discover.ToolAgy && loc.Inbound == discover.InboundHTTP && loc.InboundTarget != "")) && loc.Inbound != discover.InboundRefuse && loc.Inbound != discover.InboundHold {
		stage = "store"
		return r.acceptMailbox(ctx, loc, in, fromAs)
	}
	if loc.Tool == discover.ToolCodex || loc.Tool == discover.ToolAgy {
		return Result{Verdict: "UNSUPPORTED", Reason: "native provider endpoint/queue binding not qualified (session not enrolled: its owner runs fleet-mesh enroll-agy or enroll-codex with --mailbox-consent, and refresh-bindings keeps the lease alive); terminal injection disabled", ToSession: loc.SessionID, ToName: loc.Name}, 409
	}
	if loc.Inbox == discover.InboxNone {
		return Result{Verdict: "NO_SESSION", Reason: fmt.Sprintf("session %s (%s) has no inbox (socket gone or codex pane unknown)", loc.Name, loc.SessionID), ToSession: loc.SessionID, ToName: loc.Name}, 409
	}
	if loc.Inbox == discover.InboxUDS && loc.Inbound == discover.InboundRefuse {
		r.log.Info("deliver", "event", "deliver", "path", "predial", "from_host", in.FromHost, "from_session", in.FromSession, "to_host", r.cfg.Host, "to_session", loc.SessionID, "to_name", loc.Name, "bytes", len(in.Body), "verdict", "REFUSED_BY_RECEIVER", "inbound_source", loc.InboundSource)
		return Result{Verdict: "REFUSED_BY_RECEIVER", Reason: "receiver's crossSessionInbound is refuse (" + loc.InboundReason + "); not dialed, as of the last discovery scan", ToSession: loc.SessionID, ToName: loc.Name}, 502
	}
	if r.limits.Duplicate(loc.SessionID, in.Body) {
		return Result{Verdict: "DROPPED_DUPLICATE", Reason: "identical body to the same session within 10 s (mirrors Claude Code's own repeat drop)", ToSession: loc.SessionID, ToName: loc.Name}, 200
	}
	if loc.Inbox == discover.InboxTmux {
		msgID := wire.NewID()
		v, reason := r.deliverTmux(ctx, loc, in, fromAs, msgID)
		r.log.Info("deliver", "event", "deliver", "path", "tmux", "from_host", in.FromHost, "from_session", in.FromSession, "to_host", r.cfg.Host, "to_session", loc.SessionID, "to_name", loc.Name, "bytes", len(in.Body), "verdict", v, "msg_id", msgID)
		code := map[string]int{"QUEUED": 202, "HELD": 202, "NO_SESSION": 409, "RATE_LIMITED": 429, "REFUSED": 502, "UNKNOWN": 504}[v]
		res := Result{Verdict: v, Reason: reason, MsgID: msgID, ToSession: loc.SessionID, ToName: loc.Name, FromAs: fromAs}
		if code == 429 {
			res.RetryAfterS = int(math.Ceil(time.Duration(r.cfg.DiscoverEvery).Seconds()))
		}
		return res, code
	}
	stage = "deliver"
	rs, err := r.replyFor(in.FromHost, in.FromSession)
	if err != nil {
		return Result{Verdict: "UNKNOWN", Reason: "reply socket: " + err.Error()}, 500
	}
	frame, err := wire.NewFrame("uds:"+rs.path, fromAs, wire.ModePrompting, in.Body)
	if err != nil {
		return Result{Verdict: "INVALID", Reason: err.Error()}, 422
	}
	line, err := frame.Line()
	if err != nil {
		return Result{Verdict: "UNKNOWN", Reason: "encode: " + err.Error()}, 500
	}
	v, reason, _ := r.deliver(ctx, loc.SocketPath, line, 5*time.Second)
	r.log.Info("deliver", "event", "deliver", "from_host", in.FromHost, "from_session", in.FromSession, "to_host", r.cfg.Host, "to_session", loc.SessionID, "to_name", loc.Name, "bytes", len(line), "verdict", string(v), "msg_id", frame.MsgID)
	code = 202
	switch v {
	case wire.Refused:
		code = 502
	case wire.Unknown:
		code = 504
	case wire.Queued:
		if loc.Inbound == discover.InboundHold {
			reason += "; HELD_EXPECTED: receiver's crossSessionInbound is hold (" + loc.InboundReason + "), so it shows a notice and does not deliver until its user accepts"
		}
	}
	return Result{Verdict: string(v), Reason: reason, MsgID: frame.MsgID, ToSession: loc.SessionID, ToName: loc.Name, FromAs: fromAs, ReplyTo: "uds:" + rs.path}, code
}

func (r *Relay) logAuth(where string, d tsauth.Decision) {
	r.metrics.countAuth(where, d.Allowed)
	r.log.Info("auth", "event", "auth", "where", where, "allowed", d.Allowed, "reason", d.Reason, "ip", d.Ident.IP, "node", d.Ident.Node, "tags", d.Ident.Tags)
}

func (r *Relay) Serve(ctx context.Context) error {
	initCtx, initCancel := context.WithTimeout(ctx, 25*time.Second)
	r.Rescan(initCtx)
	initCancel()
	if err := os.MkdirAll(r.cfg.ReplyDir, 0o700); err != nil {
		return err
	}
	srv := &http.Server{Handler: r.Handler(), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", r.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", r.cfg.Listen, err)
	}
	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(ln) }()
	if r.cfg.DevLoopback {
		_, port, _ := net.SplitHostPort(r.cfg.Listen)
		lo, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			return fmt.Errorf("dev loopback listen: %w", err)
		}
		go func() { errc <- srv.Serve(lo) }()
	}
	r.log.Info("serve", "event", "serve", "host", r.cfg.Host, "listen", r.cfg.Listen, "dev_loopback", r.cfg.DevLoopback, "allow_nodes", r.cfg.AllowNodes, "allow_tags", r.cfg.AllowTags, "reply_dir", r.cfg.ReplyDir)
	t := time.NewTicker(time.Duration(r.cfg.DiscoverEvery))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
			r.closeReplies()
			return nil
		case err := <-errc:
			if !errors.Is(err, http.ErrServerClosed) {
				return err
			}
		case <-t.C:
			tctx, tcancel := context.WithTimeout(ctx, 25*time.Second)
			rep := r.Rescan(tctx)
			r.publish(tctx, rep)
			tcancel()
		}
	}
}

func (r *Relay) publish(ctx context.Context, rep discover.Report) {
	if r.cfg.FCPURL == "" {
		return
	}
	hid := r.cfg.PublishHid()
	if CheckProbeExcluded(r.cfg.Host, hid) != nil {
		return
	}
	r.metrics.startPublish(time.Now(), rep.ObservedAt)
	rep.Host = hid
	b, _ := json.Marshal(rep)
	url := strings.TrimRight(r.cfg.FCPURL, "/") + "/v1/hosts/" + hid + "/sessions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(b))
	if err != nil {
		r.metrics.countPublish("request_error", time.Now())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		r.metrics.countPublish("transport_error", time.Now())
		r.log.Warn("publish", "event", "publish", "url", url, "error", err.Error())
		return
	}
	defer resp.Body.Close()
	r.metrics.publishResponse(resp.StatusCode)
	if resp.StatusCode/100 != 2 {
		r.metrics.countPublish("http_error", time.Now())
		r.log.Warn("publish", "event", "publish", "url", url, "status", resp.StatusCode, "sessions", len(rep.Sessions),
			"reason", publishReason(resp.Body))
		return
	}
	r.metrics.countPublish("ok", time.Now())
	r.log.Info("publish", "event", "publish", "url", url, "status", resp.StatusCode, "sessions", len(rep.Sessions))
}

func publishReason(body io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(body, 300))
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(b))
}

func (r *Relay) Forward(ctx context.Context, toHost, target string, in Inbound) (Result, int, error) {
	if _, assocRole := ClassifyAssociateHost(toHost); assocRole != "" {
		if in.RequireReply {
			return Result{}, 0, fmt.Errorf("reply route unavailable for %s: %w", toHost, ErrExcludedHost)
		}
		if assocRole == "consented_associate" {
			_, res, err := StageAssociateOutbox(r.outboxDir, toHost, target, in)
			if err != nil {
				return Result{}, 0, err
			}
			return res, 202, nil
		}
		_, _, err := StageAssociateOutbox(r.outboxDir, toHost, target, in)
		if r.log != nil {
			r.log.Warn("deliver", "event", "deliver", "verdict", "refused_excluded", "from_host", r.cfg.Host,
				"from_session", in.FromSession, "to_host", toHost, "to_session", target, "reason", err.Error())
		}
		return Result{}, 0, err
	}
	if err := CheckProbeExcluded(toHost, toHost); err != nil {
		if errors.Is(err, ErrExcludedHost) && r.log != nil {
			r.log.Warn("deliver", "event", "deliver", "verdict", "refused_excluded", "from_host", r.cfg.Host,
				"from_session", in.FromSession, "to_host", toHost, "to_session", target, "reason", err.Error())
		}
		return Result{}, 0, err
	}
	addr, src, err := r.peers.Resolve(ctx, toHost)
	if err != nil {
		if errors.Is(err, ErrExcludedHost) && r.log != nil {
			r.log.Warn("deliver", "event", "deliver", "verdict", "refused_excluded", "from_host", r.cfg.Host,
				"from_session", in.FromSession, "to_host", toHost, "to_session", target, "reason", err.Error())
		}
		return Result{}, 0, err
	}
	r.log.Debug("peer", "event", "peer_resolve", "to_host", toHost, "addr", addr, "source", string(src))
	return PostInbox(ctx, r.client, addr, target, in)
}

func PostInbox(ctx context.Context, client *http.Client, addr, target string, in Inbound) (Result, int, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	b, _ := json.Marshal(in)
	url := "http://" + addr + "/v1/inbox/" + neturl.PathEscape(target)
	if in.RequireReply {
		url += "/require-reply"
		strictClient := *client
		strictClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &strictClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return Result{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Result{}, 0, err
	}
	defer resp.Body.Close()
	var res Result
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if jerr := json.Unmarshal(rb, &res); jerr != nil {
		return Result{Verdict: "UNKNOWN", Reason: fmt.Sprintf("relay answered %d with a non-JSON body", resp.StatusCode)}, resp.StatusCode, nil
	}
	return res, resp.StatusCode, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (r *Relay) replyPath(host, session string) string {
	return filepath.Join(r.cfg.ReplyDir, sanitizeSeg(host), sanitizeSeg(session)+".sock")
}

func sanitizeSeg(s string) string {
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
