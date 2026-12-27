package relay

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/wire"
)

// replySock is one listener the relay owns on behalf of a remote sender.
// The frame delivered to a local session carries from="uds:<path>", so the
// local Claude's SendMessage reply (replies reach any uds path,
// inside or outside cc-socks) and any peer_message_status control frame land
// here, and the relay forwards them to the remote sender's host.
type replySock struct {
	host, session string
	path          string
	ln            net.Listener
}

func (r *Relay) replyFor(host, session string) (*replySock, error) {
	key := host + "/" + session
	r.mu.Lock()
	defer r.mu.Unlock()
	if rs, ok := r.replies[key]; ok {
		return rs, nil
	}
	path := r.replyPath(host, session)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(path) // a stale socket from a previous run
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	rs := &replySock{host: host, session: session, path: path, ln: ln}
	r.replies[key] = rs
	go r.serveReply(rs)
	return rs, nil
}

func (r *Relay) closeReplies() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, rs := range r.replies {
		rs.ln.Close()
		_ = os.Remove(rs.path)
		delete(r.replies, k)
	}
}

// serveReply reads frames on a reply socket. Each connection carries one or
// more newline-terminated JSON objects; the receiver (a Claude session)
// closes after writing. Mirrors the inbox: 30 s first-line timeout, 1 MiB
// line cap, non-JSON dropped.
func (r *Relay) serveReply(rs *replySock) {
	for {
		c, err := rs.ln.Accept()
		if err != nil {
			return
		}
		go r.readReply(rs, c)
	}
}

type anyFrame struct {
	Type      string `json:"type"`
	Action    string `json:"action"`
	Status    string `json:"status"`
	Reason    string `json:"reason"`
	From      string `json:"from"`
	OrigMsgID string `json:"orig_msg_id"`
	MsgID     string `json:"msg_id"`
	Message   struct {
		Content string `json:"content"`
	} `json:"message"`
}

func (r *Relay) readReply(rs *replySock, c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		var f anyFrame
		if err := json.Unmarshal(line, &f); err != nil {
			r.log.Warn("reply", "event", "reply_drop", "reply_for", rs.host+"/"+rs.session, "reason", "not json", "bytes", len(line))
			continue
		}
		switch {
		case f.Type == "auth":
			continue // optional on Linux; never checked, never logged
		case f.Type == "control" && f.Action == "peer_message_status":
			ev := StatusEvent{Status: f.Status, Reason: f.Reason, OrigMsgID: f.OrigMsgID, From: f.From, At: time.Now()}
			r.mu.Lock()
			r.statuses[f.OrigMsgID] = ev
			r.mu.Unlock()
			r.log.Info("status", "event", "peer_message_status", "reply_for", rs.host+"/"+rs.session, "status", f.Status, "orig_msg_id", f.OrigMsgID, "from", f.From)
			r.forwardStatus(rs, ev)
		case f.Type == "user":
			r.forwardReply(rs, f)
		default:
			r.log.Warn("reply", "event", "reply_drop", "reply_for", rs.host+"/"+rs.session, "reason", "unknown frame type "+f.Type)
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
		r.log.Warn("reply", "event", "reply_read_error", "reply_for", rs.host+"/"+rs.session, "error", err.Error())
	}
}

// forwardReply sends a local session's reply back to the remote sender it
// was addressed to. The local sender is identified by the frame's top-level
// from (its socket path, matched against the discovery table), never by the
// envelope's from-name, which is a claim.
func (r *Relay) forwardReply(rs *replySock, f anyFrame) {
	sock := strings.TrimPrefix(f.From, "uds:")
	r.mu.RLock()
	loc, known := r.bySock[sock]
	r.mu.RUnlock()
	if !known {
		r.log.Warn("reply", "event", "reply_drop", "reply_for", rs.host+"/"+rs.session, "reason", "from socket is not a known local session", "from", f.From)
		return
	}
	body := bodyOf(f.Message.Content)
	in := Inbound{FromHost: r.cfg.Host, FromSession: loc.SessionID, FromName: loc.Name, Body: body, MsgID: f.MsgID}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, code, err := r.Forward(ctx, rs.host, rs.session, in)
	if err != nil {
		r.log.Warn("reply", "event", "reply_forward_error", "to_host", rs.host, "to_session", rs.session, "from_session", loc.SessionID, "error", err.Error())
		return
	}
	r.log.Info("reply", "event", "reply_forward", "to_host", rs.host, "to_session", rs.session, "from_host", r.cfg.Host, "from_session", loc.SessionID, "bytes", len(body), "verdict", res.Verdict, "http", code)
}

// forwardStatus tells the remote sender's relay what happened to its message.
// For now it records it locally and logs; the remote GET /v1/status/{msg_id}
// path is served from the receiving relay, so no second hop is needed.
func (r *Relay) forwardStatus(_ *replySock, _ StatusEvent) {}

// bodyOf strips the envelope when present; a bare content is returned as is.
func bodyOf(content string) string {
	open := "<" + wire.Tag
	close := "</" + wire.Tag + ">"
	i := strings.Index(content, open)
	j := strings.LastIndex(content, close)
	if i < 0 || j < 0 {
		return content
	}
	k := strings.Index(content[i:], ">\n")
	if k < 0 {
		return content
	}
	start := i + k + 2
	if start > j {
		return content
	}
	return strings.TrimSuffix(content[start:j], "\n")
}
