package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/wire"
)

type MailboxMessage struct {
	RequireReply       bool       `json:"require_reply,omitempty"`
	Sequence           uint64     `json:"sequence"`
	MessageID          string     `json:"message_id"`
	Receipt            string     `json:"receipt"`
	ToSession          string     `json:"to_session"`
	TargetWorker       string     `json:"target_worker,omitempty"`
	FromHost           string     `json:"from_host"`
	FromSession        string     `json:"from_session"`
	FromName           string     `json:"from_name"`
	Body               string     `json:"body"`
	CorrelationID      string     `json:"correlation_id,omitempty"`
	AcceptedAt         time.Time  `json:"accepted_at"`
	AcknowledgedAt     *time.Time `json:"acknowledged_at,omitempty"`
	SourceObservedAt   *time.Time `json:"source_observed_at,omitempty"`
	ReplyObservedAt    *time.Time `json:"reply_observed_at,omitempty"`
	ReplyMessageID     string     `json:"reply_message_id,omitempty"`
	ReplySHA256        string     `json:"reply_sha256,omitempty"`
	ReplyRequestSHA256 string     `json:"reply_request_sha256,omitempty"`
	ReplyState         string     `json:"reply_state,omitempty"`
	RequestHash        string     `json:"request_sha256"`
}
type MailboxPage struct {
	Schema     string           `json:"schema"`
	Messages   []MailboxMessage `json:"messages"`
	NextCursor uint64           `json:"next_cursor"`
	More       bool             `json:"more"`
	Delivery   string           `json:"delivery"`
	NativeWake string           `json:"native_wake"`
}
type MailboxAction struct {
	MessageID  string    `json:"message_id"`
	Receipt    string    `json:"receipt"`
	ObservedAt time.Time `json:"observed_at"`
	Body       string    `json:"body,omitempty"`

	RequestSHA256 string `json:"request_sha256,omitempty"`
	Source        string `json:"source,omitempty"`
}
type mailboxEvent struct {
	Kind    string         `json:"kind"`
	Message MailboxMessage `json:"message"`
}
type mailboxStore struct {
	mu        sync.Mutex
	path      string
	file      *os.File
	size      int64
	messages  []MailboxMessage
	failed    error
	noAckSeen map[string]time.Time
	now       func() time.Time
}

func openMailbox(path string) (*mailboxStore, error) {
	if path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("mailbox path must be absolute")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	di, err := os.Lstat(dir)
	if err != nil || !di.IsDir() || di.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("mailbox directory must be private and not a symlink")
	}
	s := &mailboxStore{path: path, noAckSeen: make(map[string]time.Time), now: time.Now}
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if e != nil {
			return nil, e
		}
		e = f.Sync()
		f.Close()
		if e != nil {
			return nil, e
		}
		for _, d := range []string{dir, filepath.Dir(dir)} {
			df, err := os.Open(d)
			if err != nil {
				return nil, err
			}
			err = df.Sync()
			df.Close()
			if err != nil {
				return nil, err
			}
		}
		return openMailbox(path)
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 || fi.Size() > 32<<20 {
		return nil, errors.New("mailbox file unsafe or over size limit")
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			f.Close()
		}
	}()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.New("mailbox already owned by another process")
	}
	pinned, err := f.Stat()
	if err != nil || !os.SameFile(fi, pinned) {
		return nil, errors.New("mailbox identity changed while opening")
	}
	if st, ok := pinned.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return nil, errors.New("mailbox owner mismatch")
	}
	s.file = f
	s.size = fi.Size()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 4096), 64<<10)
	for scan.Scan() {
		var e mailboxEvent
		if json.Unmarshal(scan.Bytes(), &e) != nil {
			return nil, errors.New("mailbox journal malformed; refused")
		}
		if err = s.apply(e, true); err != nil {
			return nil, err
		}
	}
	if err = scan.Err(); err != nil {
		return nil, err
	}
	if fi.Size() > 0 {
		b := []byte{0}
		if _, err = f.ReadAt(b, fi.Size()-1); err != nil || b[0] != '\n' {
			return nil, errors.New("mailbox partial journal; reconciliation required")
		}
	}
	keep = true
	return s, nil
}

func (s *mailboxStore) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
}

func intentHash(m MailboxMessage) string {
	var b []byte
	if m.TargetWorker != "" {
		b, _ = json.Marshal([]string{m.ToSession, m.TargetWorker, m.FromHost, m.FromSession, m.FromName, m.Body, m.CorrelationID})
	} else {
		b, _ = json.Marshal([]string{m.ToSession, m.FromHost, m.FromSession, m.FromName, m.Body, m.CorrelationID})
	}
	if m.RequireReply {
		b = append([]byte("require_reply:"), b...)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func noAckContentHash(target, targetWorker, body string) string {
	sum := sha256.Sum256([]byte(target + "\x00" + targetWorker + "\x00" + body))
	return hex.EncodeToString(sum[:])
}

func isNoAckLoopBody(body string) bool {
	return strings.Contains(strings.ToUpper(body), "[NO-ACK-LOOP]")
}

func immutableMessage(m MailboxMessage) MailboxMessage {
	m.AcknowledgedAt = nil
	m.SourceObservedAt = nil
	m.ReplyState = ""
	m.ReplyMessageID = ""
	m.ReplySHA256 = ""
	m.ReplyRequestSHA256 = ""
	m.ReplyObservedAt = nil
	return m
}

func (s *mailboxStore) apply(e mailboxEvent, replay bool) error {
	m := e.Message
	if m.RequestHash != intentHash(m) || m.MessageID == "" || m.Receipt == "" || m.ToSession == "" || m.AcceptedAt.IsZero() || len(m.Body) > 16000 {
		return errors.New("invalid mailbox intent")
	}
	switch e.Kind {
	case "accepted":
		if m.Sequence != uint64(len(s.messages)+1) || m != immutableMessage(m) || len(s.messages) >= 4096 {
			return errors.New("invalid mailbox sequence or initial state")
		}
		for _, prior := range s.messages {
			if prior.MessageID == m.MessageID {
				return errors.New("duplicate durable intent")
			}
		}
		s.messages = append(s.messages, m)
		if isNoAckLoopBody(m.Body) {
			if s.noAckSeen == nil {
				s.noAckSeen = make(map[string]time.Time)
			}
			s.noAckSeen[noAckContentHash(m.ToSession, m.TargetWorker, m.Body)] = m.AcceptedAt
		}
	case "acknowledged", "reply_attempted":
		for i, prior := range s.messages {
			if prior.MessageID != m.MessageID || prior.ToSession != m.ToSession {
				continue
			}
			if immutableMessage(prior) != immutableMessage(m) {
				return errors.New("mailbox immutable intent changed")
			}
			if e.Kind == "acknowledged" {
				if prior.AcknowledgedAt != nil || m.AcknowledgedAt == nil || m.SourceObservedAt == nil || m.SourceObservedAt.Before(m.AcceptedAt) || m.SourceObservedAt.After(m.AcknowledgedAt.Add(5*time.Second)) || m.ReplyState != prior.ReplyState || m.ReplyMessageID != prior.ReplyMessageID || m.ReplySHA256 != prior.ReplySHA256 {
					return errors.New("invalid acknowledgment transition")
				}
			} else {
				if prior.ReplyState != "" || m.ReplyState != "attempted_delivery_unknown" || m.ReplyMessageID == "" || len(m.ReplySHA256) != 64 || (m.ReplyRequestSHA256 != prior.RequestHash && !(replay && m.ReplyRequestSHA256 == "")) || m.ReplyObservedAt == nil || m.ReplyObservedAt.Before(m.AcceptedAt) {
					return errors.New("invalid reply transition")
				}
			}
			s.messages[i] = m
			return nil
		}
		return errors.New("mailbox event without original intent")
	default:
		return errors.New("unknown mailbox event")
	}
	return nil
}

func (s *mailboxStore) checkJournal() error {
	if s.failed != nil {
		return s.failed
	}
	if s.file == nil {
		return errors.New("mailbox closed")
	}
	st, err := s.file.Stat()
	current, lerr := os.Lstat(s.path)
	if err != nil || lerr != nil || !os.SameFile(st, current) || !current.Mode().IsRegular() || current.Mode().Perm()&0o077 != 0 || st.Size() != s.size {
		s.failed = errors.New("mailbox identity or size changed; reconciliation required")
		return s.failed
	}
	return nil
}

func (s *mailboxStore) canQueue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkJournal() == nil && len(s.messages) < 4096 && s.size < 32<<20
}

func (s *mailboxStore) append(e mailboxEvent) error {
	if err := s.checkJournal(); err != nil {
		return err
	}
	shadow := mailboxStore{messages: append([]MailboxMessage(nil), s.messages...)}
	if err := shadow.apply(e, false); err != nil {
		return err
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	f := s.file
	if s.size+int64(len(b)) > 32<<20 {
		return errors.New("mailbox journal capacity reached")
	}
	n, err := f.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		s.failed = errors.New("mailbox write ambiguous; reconciliation required")
		return s.failed
	}
	s.size += int64(len(b))
	err = s.apply(e, false)
	if err != nil {
		s.failed = err
	}
	return err
}

func (s *mailboxStore) currentTime() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *mailboxStore) accept(target string, in Inbound) (MailboxMessage, error) {
	m, _, err := s.acceptWithWorker(target, "", in)
	return m, err
}

func (s *mailboxStore) acceptWithWorker(target, targetWorker string, in Inbound) (MailboxMessage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(in.Body) > 16000 || len(in.FromName) > 256 || len(in.FromSession) > 128 || len(in.MsgID) > 128 || len(in.CorrelationID) > 128 {
		return MailboxMessage{}, false, errors.New("mailbox intent exceeds bounds")
	}
	now := s.currentTime()
	if isNoAckLoopBody(in.Body) {
		chash := noAckContentHash(target, targetWorker, in.Body)
		if s.noAckSeen == nil {
			s.noAckSeen = make(map[string]time.Time)
		}
		if prevAt, ok := s.noAckSeen[chash]; ok && now.Sub(prevAt) < 60*time.Second {
			for i := len(s.messages) - 1; i >= 0; i-- {
				pm := s.messages[i]
				if pm.ToSession == target && pm.TargetWorker == targetWorker && pm.Body == in.Body {
					return pm, true, nil
				}
			}
			return MailboxMessage{ToSession: target, TargetWorker: targetWorker, Body: in.Body}, true, nil
		}
	}
	m := MailboxMessage{RequireReply: in.RequireReply, ToSession: target, TargetWorker: targetWorker, FromHost: in.FromHost, FromSession: in.FromSession, FromName: in.FromName, Body: in.Body, CorrelationID: in.CorrelationID, AcceptedAt: now}
	m.RequestHash = intentHash(m)
	if in.MsgID != "" {
		for _, old := range s.messages {
			if old.MessageID == in.MsgID {
				if old.RequestHash != m.RequestHash {
					return MailboxMessage{}, false, errors.New("message id reused with different intent")
				}
				return old, false, nil
			}
		}
	}
	if len(s.messages) >= 4096 {
		return MailboxMessage{}, false, errors.New("mailbox capacity reached; no intent discarded")
	}
	id := in.MsgID
	if id == "" {
		id = wire.NewID()
	}
	m.Sequence = uint64(len(s.messages) + 1)
	m.MessageID = id
	m.Receipt = wire.NewID()
	return m, false, s.append(mailboxEvent{Kind: "accepted", Message: m})
}

func (s *mailboxStore) page(target string, cursor uint64) MailboxPage {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := MailboxPage{Schema: "fleet.mailbox.v1", Messages: []MailboxMessage{}, NextCursor: cursor, Delivery: "unknown", NativeWake: "unsupported"}
	parentCID, worker, isVirtual := discover.ParseVirtualSwarmWorker(target, "")
	for _, m := range s.messages {
		matched := m.ToSession == target || (isVirtual && m.ToSession == parentCID && m.TargetWorker == worker)
		if !matched || m.Sequence <= cursor {
			continue
		}
		if len(p.Messages) == 100 {
			p.More = true
			break
		}
		p.Messages = append(p.Messages, m)
		p.NextCursor = m.Sequence
	}
	return p
}

func (s *mailboxStore) act(target string, a MailboxAction, reply bool) (MailboxMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	parentCID, worker, isVirtual := discover.ParseVirtualSwarmWorker(target, "")
	for _, m := range s.messages {
		matched := m.ToSession == target || (isVirtual && m.ToSession == parentCID && m.TargetWorker == worker)
		if !matched || m.MessageID != a.MessageID || m.Receipt != a.Receipt {
			continue
		}
		if a.RequestSHA256 != "" && a.RequestSHA256 != m.RequestHash {
			return m, errors.New("request digest does not match message")
		}
		if reply && a.Source != "" && a.Source != "receiver" {
			return m, errors.New("terminal reply requires receiver action, not mirrored or sidecar acknowledgment")
		}
		now := s.currentTime()
		if a.ObservedAt.IsZero() || a.ObservedAt.After(now.Add(5*time.Second)) || a.ObservedAt.Before(m.AcceptedAt) {
			return m, errors.New("invalid source observation time")
		}
		if reply {
			if m.ReplyState != "" {
				return m, errors.New("reply already attempted; reconcile, do not resend")
			}
			if strictIntakePaused && m.RequireReply {
				return m, errors.New(strictPauseReason)
			}
			m.ReplyState = "attempted_delivery_unknown"
			m.ReplyMessageID = wire.NewID()
			m.ReplyObservedAt = &a.ObservedAt
			sum := sha256.Sum256([]byte(a.Body))
			m.ReplySHA256 = hex.EncodeToString(sum[:])
			m.ReplyRequestSHA256 = m.RequestHash
			return m, s.append(mailboxEvent{Kind: "reply_attempted", Message: m})
		}
		if m.AcknowledgedAt != nil {
			return m, nil
		}
		m.AcknowledgedAt = &now
		m.SourceObservedAt = &a.ObservedAt
		return m, s.append(mailboxEvent{Kind: "acknowledged", Message: m})
	}
	return MailboxMessage{}, errors.New("message or receipt not found for destination")
}

func (r *Relay) mailboxHostAuthorized(req *http.Request) bool {
	d := r.policy.Authenticate(req.Context(), r.whois, req.RemoteAddr)
	return d.Allowed && (!d.Teammate || mesh.IsStudioHost(d.Ident.Node)) && ((r.cfg.DevLoopback && d.Ident.Node == "localhost") || discover.ShortHost(d.Ident.Node) == discover.ShortHost(r.cfg.Host))
}

func (r *Relay) replyMailboxReady(loc discover.Local, session string) bool {
	if r.mailbox == nil || loc.SessionID != session || loc.ThreadID != session || loc.ParentThreadID != "" || loc.TargetWorker != "" || !loc.MailboxEnabled || loc.IdentitySource != "native_owner_pid_start" || loc.Inbound == discover.InboundRefuse || loc.Inbound == discover.InboundHold {
		return false
	}
	owners, err := discover.BindNativeOwners(r.cfg.ProviderBindings, r.cfg.Host, r.bindingProc, time.Now(), nil)
	if err != nil {
		return false
	}
	for _, owner := range owners {
		if owner.SessionID == session && owner.Tool == loc.Tool && owner.PID == loc.PID && owner.ProcStart == loc.ProcStart && owner.MailboxEnabled {
			return r.mailbox.canQueue()
		}
	}
	return false
}

func (r *Relay) mailboxReadyHandler(w http.ResponseWriter, req *http.Request) {
	if !r.mailboxHostAuthorized(req) {
		writeJSON(w, 403, Result{Verdict: "DENIED", Reason: "own host required"})
		return
	}
	if strictIntakePaused {
		writeJSON(w, http.StatusConflict, Result{Verdict: "REFUSED", Reason: strictPauseReason})
		return
	}
	session := req.PathValue("session")
	loc, why, _ := r.resolveTarget(session)
	if why != "" || !r.replyMailboxReady(loc, session) {
		writeJSON(w, 409, Result{Verdict: "REFUSED", Reason: "sender_reply_route_unavailable"})
		return
	}
	writeJSON(w, 200, map[string]any{"ready": true, "session_id": session})
}

func (r *Relay) mailboxAuthorized(req *http.Request) (discover.Local, bool) {
	if !r.mailboxHostAuthorized(req) {
		return discover.Local{}, false
	}
	sess := req.PathValue("session")
	loc, why := r.Resolve(sess)
	if why != "" {
		loc, why, _ = r.resolveTarget(sess)
	}
	return loc, why == "" && loc.MailboxEnabled && loc.Inbound != discover.InboundRefuse && loc.Inbound != discover.InboundHold
}

func (r *Relay) mailboxHandler(w http.ResponseWriter, req *http.Request) {
	loc, ok := r.mailboxAuthorized(req)
	if !ok {
		writeJSON(w, 403, Result{Verdict: "DENIED", Reason: "own-host qualified logical session and mailbox consent required"})
		return
	}
	if r.mailbox == nil {
		writeJSON(w, 503, Result{Verdict: "UNSUPPORTED", Reason: "durable mailbox not configured"})
		return
	}
	targetKey := loc.SessionID
	if loc.ParentThreadID != "" {
		if loc.TargetWorker != "" {
			targetKey = loc.ParentThreadID + ":" + loc.TargetWorker
		} else if req.Method != "GET" {
			targetKey = loc.ParentThreadID
		}
	}
	if req.Method == "GET" {
		cursor := uint64(0)
		if q := req.URL.Query().Get("cursor"); q != "" {
			v, e := strconv.ParseUint(q, 10, 64)
			if e != nil {
				writeJSON(w, 422, Result{Verdict: "INVALID", Reason: "invalid cursor"})
				return
			}
			cursor = v
		}
		writeJSON(w, 200, r.mailbox.page(targetKey, cursor))
		return
	}
	var a MailboxAction
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&a) != nil {
		writeJSON(w, 422, Result{Verdict: "INVALID", Reason: "invalid mailbox action"})
		return
	}
	reply := req.PathValue("action") == "reply"
	if !reply && req.PathValue("action") != "ack" {
		writeJSON(w, 404, Result{Verdict: "INVALID", Reason: "unknown action"})
		return
	}
	if reply {
		if err := wire.CheckText(a.Body, r.cfg.MaxChars); err != nil {
			writeJSON(w, 422, Result{Verdict: "INVALID", Reason: err.Error()})
			return
		}
	}
	m, err := r.mailbox.act(targetKey, a, reply)
	if err != nil {
		writeJSON(w, 409, Result{Verdict: "REFUSED", Reason: err.Error()})
		return
	}
	if !reply {
		writeJSON(w, 200, map[string]any{"verdict": "ACKNOWLEDGED", "message_id": m.MessageID, "source_observed_at": m.SourceObservedAt, "received_at": m.AcknowledgedAt, "task_completion": "unknown"})
		return
	}
	in := Inbound{RequireReply: m.RequireReply, FromHost: r.cfg.Host, FromSession: targetKey, FromName: loc.Name, Body: a.Body, MsgID: m.ReplyMessageID, CorrelationID: m.MessageID}
	res, code, err := r.Forward(req.Context(), m.FromHost, m.FromSession, in)
	if err != nil {
		writeJSON(w, 504, Result{Verdict: "UNKNOWN", Reason: "reply attempt persisted; remote delivery unknown; no automatic retry"})
		return
	}
	writeJSON(w, code, res)
}

func extractBodyLeadingWorker(body string) string {
	fields := strings.Fields(strings.TrimSpace(body))
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "@") {
		return ""
	}
	cand := strings.TrimPrefix(fields[0], "@")
	cand = strings.TrimRight(cand, ":,;")
	if discover.ValidSwarmWorkerName(cand) {
		return cand
	}
	return ""
}

func readLoopbackRuntimeWakeEndpoint(cid, fallbackTarget string) (string, string) {
	targetURL := ""
	if strings.HasPrefix(fallbackTarget, "http://127.0.0.1:") || strings.HasPrefix(fallbackTarget, "http://localhost:") {
		targetURL = fallbackTarget
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" || !strings.Contains(cid, "-") || discover.IsHazard5CID(cid) {
		return targetURL, ""
	}
	epFile := filepath.Join(home, ".gemini", "antigravity-cli", "runtime", "sessions", strings.ToLower(strings.TrimSpace(cid))+".json")
	st, err := os.Lstat(epFile)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 || st.Size() <= 0 || st.Size() > 64<<10 {
		return targetURL, ""
	}
	perm := st.Mode().Perm()
	if perm != 0o600 && perm != 0o644 {
		return targetURL, ""
	}
	raw, err := os.ReadFile(epFile)
	if err != nil {
		return targetURL, ""
	}
	var doc struct {
		LsAddress string `json:"ls_address"`
		Host      string `json:"host"`
		Port      int    `json:"port"`
		Token     string `json:"csrf_token"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return targetURL, ""
	}
	if targetURL == "" {
		addr := strings.TrimPrefix(strings.TrimSpace(doc.LsAddress), "http://")
		if strings.HasPrefix(addr, "127.0.0.1:") || strings.HasPrefix(addr, "localhost:") {
			portStr := addr[strings.Index(addr, ":")+1:]
			if p, perr := strconv.Atoi(portStr); perr == nil && p >= 1 && p <= 65535 {
				targetURL = fmt.Sprintf("http://127.0.0.1:%d", p)
			}
		} else if doc.Port >= 1 && doc.Port <= 65535 && (doc.Host == "127.0.0.1" || doc.Host == "localhost") {
			targetURL = fmt.Sprintf("http://127.0.0.1:%d", doc.Port)
		}
	}
	return targetURL, strings.TrimSpace(doc.Token)
}

func (r *Relay) wakeAgyLoopback(ctx context.Context, cid, inboundTarget, msgID, fromAs, targetWorker, body string) bool {
	if discover.IsHazard5CID(cid) {
		return false
	}
	targetURL, token := readLoopbackRuntimeWakeEndpoint(cid, inboundTarget)
	defer func() {
		token = ""
	}()
	woken := false
	if targetURL != "" && (strings.HasPrefix(targetURL, "http://127.0.0.1:") || strings.HasPrefix(targetURL, "http://localhost:")) {
		wctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		payload, _ := json.Marshal(map[string]string{
			"conversation_id": cid,
			"message_id":      msgID,
			"from":            fromAs,
			"target_worker":   targetWorker,
			"body":            body,
		})
		req, err := http.NewRequestWithContext(wctx, http.MethodPost, strings.TrimRight(targetURL, "/")+"/v1/wake", bytes.NewReader(payload))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			if token != "" {
				req.Header.Set("X-Antigravity-Csrf-Token", token)
			}
			hc := &http.Client{Timeout: 1500 * time.Millisecond}
			resp, derr := hc.Do(req)
			if derr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					woken = true
				}
			}
		}
		cancel()
	}
	if !woken && r.agyWakeCLI != nil {
		wctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		if r.agyWakeCLI(wctx, cid, fromAs, body) == nil {
			woken = true
		}
		cancel()
	}
	return woken
}

func (r *Relay) invokeWorkerBridge(ctx context.Context, swarmCID, targetWorker, fromAs, body string) {
	if swarmCID == "" || targetWorker == "" || discover.IsHazard5CID(swarmCID) {
		return
	}
	if r.workerBridge != nil {
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = r.workerBridge(wctx, swarmCID, targetWorker, fromAs, body)
		cancel()
		return
	}
	bin, err := exec.LookPath("agy-mesh-worker-bridge")
	if err != nil || bin == "" {
		if r.log != nil {
			r.log.Warn("worker_bridge_skipped", "reason", "agy-mesh-worker-bridge not found on PATH; the durable mailbox copy is still stored")
		}
		return
	}
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(wctx, bin, "deliver", "--swarm", swarmCID, "--worker", targetWorker, "--from", fromAs, "--text", body, "--json")
	cmd.Stdin = nil
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Run(); err != nil && r.log != nil {
		r.log.Warn("worker_bridge_failed", "error", err.Error())
	}
}

func (r *Relay) acceptMailbox(ctx context.Context, loc discover.Local, in Inbound, fromAs string) (Result, int) {
	if r.mailbox == nil {
		return Result{Verdict: "UNSUPPORTED", Reason: "durable mailbox not configured"}, 409
	}
	mailboxTarget := loc.SessionID
	targetWorker := loc.TargetWorker
	if loc.ParentThreadID != "" {
		mailboxTarget = loc.ParentThreadID
		if targetWorker == "" {
			_, targetWorker, _ = discover.ParseVirtualSwarmWorker(loc.ThreadID, loc.ParentThreadID)
		}
	} else if p, w, ok := discover.ParseVirtualSwarmWorker(loc.SessionID, ""); ok {
		mailboxTarget = p
		targetWorker = w
	} else if !in.RequireReply && targetWorker == "" && loc.Tool == discover.ToolAgy {
		targetWorker = extractBodyLeadingWorker(in.Body)
	}
	if discover.IsHazard5CID(mailboxTarget) {
		return Result{Verdict: "REFUSED", Reason: "hazard_5_banned_cid_refused", ToSession: mailboxTarget, ToName: loc.Name}, 403
	}
	m, dup, err := r.mailbox.acceptWithWorker(mailboxTarget, targetWorker, in)
	if err != nil {
		return Result{Verdict: "REFUSED", Reason: fmt.Sprintf("durable mailbox: %s", err)}, 409
	}
	if dup {
		return Result{Verdict: "DROPPED_DUPLICATE", Reason: "duplicate [NO-ACK-LOOP] content hash suppressed within 60s window", MsgID: m.MessageID, ToSession: mailboxTarget, ToName: loc.Name, TargetWorker: targetWorker}, 200
	}
	if targetWorker != "" {
		r.invokeWorkerBridge(ctx, mailboxTarget, targetWorker, fromAs, in.Body)
	}
	woken := false
	if loc.Tool == discover.ToolAgy && (loc.Inbound == discover.InboundHTTP || loc.InboundTarget != "") {
		woken = r.wakeAgyLoopback(ctx, mailboxTarget, loc.InboundTarget, m.MessageID, fromAs, targetWorker, in.Body)
	}
	reason := "durably queued for explicit tool-boundary pull; native wake unsupported; acceptance is not consumption"
	if woken {
		reason = "durably queued for explicit tool-boundary pull; loopback InboundHTTP wake dispatched; acceptance is not consumption"
	}
	return Result{Verdict: "ACCEPTED", Reason: reason, MsgID: m.MessageID, ToSession: mailboxTarget, ToName: loc.Name, TargetWorker: targetWorker}, 202
}
