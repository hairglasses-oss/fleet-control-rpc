// Package wire builds and writes the one-line frame a Claude Code inbox
// socket accepts, exactly as the native sender does. Every byte choice here
// was read off the wire and matches the native sender's envelope and
// frame.
package wire

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Tag is the envelope element name.
const Tag = "cross-session-message"

// DefaultMaxChars is our cap on one message; the inbox itself accepted a
// 1,000,346-byte line, so this cap is ours, not Claude's.
const DefaultMaxChars = 4000

// Modes a sender may claim. The relay always writes "prompting": a remote
// peer's claim is never forwarded (inbox-protocol.md §13.3).
const (
	ModePrompting = "prompting"
	ModeBypass    = "bypass"
)

var (
	// nameRE is the relay's own name rule: the receiver imposes none
	// (300-char and empty names were accepted), and a quote or '<' breaks its
	// envelope parse, so the relay refuses anything outside this set.
	nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@:/-]{0,79}$`)
	ctrlRE = regexp.MustCompile("[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
	fmtRE  = regexp.MustCompile("[\u200b-\u200f\u202a-\u202e\u2060-\u2064\u2066-\u2069\ufeff]")
)

// ValidateName returns nil when name may be written as from-name.
func ValidateName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("sender name %q: must match %s", truncate(name, 40), nameRE.String())
	}
	return nil
}

// SafeName maps a display name onto nameRE's alphabet: each run of other
// characters (spaces, quotes, '<') becomes one '-', leading characters that
// cannot start a name are dropped, and the result is cut to max runes (80 when
// max <= 0). It returns "" when nothing usable is left. Session names are free
// text (a name with spaces is common), so senders and the relay pass them
// through here instead of refusing the whole message.
func SafeName(name string, max int) string {
	if max <= 0 || max > 80 {
		max = 80
	}
	var b strings.Builder
	dash := false
	for _, r := range name {
		ok := r < utf8.RuneSelf && (r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("._@:/-", r))
		if !ok || r == '-' {
			// '-' joins the run so "a - b" reads "a-b", not "a---b".
			dash = true
			continue
		}
		if b.Len() == 0 && !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			continue
		}
		if dash && b.Len() > 0 {
			b.WriteByte('-')
		}
		dash = false
		b.WriteRune(r)
	}
	s := b.String()
	if len(s) > max {
		s = s[:max]
	}
	return strings.TrimRight(s, "-")
}

// CheckText returns the refusal reason for a body, or nil.
func CheckText(body string, maxChars int) error {
	if maxChars <= 0 {
		maxChars = DefaultMaxChars
	}
	if strings.TrimSpace(body) == "" {
		return errors.New("empty message")
	}
	if !utf8.ValidString(body) {
		return errors.New("message is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(body); n > maxChars {
		return fmt.Errorf("message is %d characters; the limit is %d", n, maxChars)
	}
	if ctrlRE.MatchString(body) {
		return errors.New("message contains control bytes (only newline and tab are allowed)")
	}
	if fmtRE.MatchString(body) {
		return errors.New("message contains zero-width or bidi format characters")
	}
	if strings.Contains(strings.ToLower(body), Tag) {
		return errors.New("message contains the envelope tag")
	}
	return nil
}

// Envelope renders the model-visible envelope, byte-identical to the native
// sender: attributes in the fixed order from, from-name, from-mode; body
// between the newlines.
func Envelope(from, fromName, mode, body string) string {
	var b strings.Builder
	b.WriteString("<" + Tag)
	if from != "" {
		b.WriteString(` from="` + from + `"`)
	}
	b.WriteString(` from-name="` + fromName + `"`)
	if mode != "" {
		b.WriteString(` from-mode="` + mode + `"`)
	}
	b.WriteString(">\n" + body + "\n</" + Tag + ">")
	return b.String()
}

// Frame is the JSON object written as one line.
type Frame struct {
	MsgV     int     `json:"msgV"`
	MsgID    string  `json:"msg_id"`
	Type     string  `json:"type"`
	Message  Message `json:"message"`
	Priority string  `json:"priority"`
	From     string  `json:"from,omitempty"`
}

// Message is the frame's message object.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// NewFrame builds a user frame. from is the sender's reply address
// ("uds:/abs/path.sock"); the receiver copies it into origin.from and dials
// it back for status frames, so it must be a socket the relay owns.
func NewFrame(from, fromName, mode, body string) (Frame, error) {
	if err := ValidateName(fromName); err != nil {
		return Frame{}, err
	}
	if from != "" && !strings.HasPrefix(from, "uds:/") {
		return Frame{}, fmt.Errorf("from %q: want uds:/abs/path", from)
	}
	return Frame{
		MsgV:     1,
		MsgID:    NewID(),
		Type:     "user",
		Message:  Message{Role: "user", Content: Envelope(from, fromName, mode, body)},
		Priority: "next",
		From:     from,
	}, nil
}

// Line encodes the frame as one newline-terminated JSON line.
func (f Frame) Line() ([]byte, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Verdict of one write. The wire has no per-message ack (measured: the
// receiver closes after EOF with zero bytes for accept, refuse and hold
// alike), so the ceiling is QUEUED; REFUSED is only a close before the frame
// was fully written.
type Verdict string

const (
	Queued  Verdict = "QUEUED"
	Refused Verdict = "REFUSED"
	Unknown Verdict = "UNKNOWN"
)

// Probe reports whether path is a live inbox socket owned by this user:
// "ok", "dead" or "unknown" with a reason. It connects and closes without
// writing; the receiver sees an empty connection and closes it (measured
// at 0.001 s on 7 sessions).
func Probe(path string) (string, string) {
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "dead", "no socket at " + path
	}
	if err != nil {
		return "unknown", "stat failed: " + err.Error()
	}
	if st.Mode()&os.ModeSocket == 0 {
		return "dead", path + " is not a unix socket"
	}
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		var ne *net.OpError
		if errors.As(err, &ne) && (strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "no such file")) {
			return "dead", "connection refused at " + path + " (stale socket)"
		}
		return "unknown", "connect failed: " + err.Error()
	}
	c.Close()
	return "ok", "connect probe succeeded"
}

// Deliver writes line to the inbox at path: connect, write, half-close, read
// until the receiver closes (bounded by settle). Returns the verdict, a
// reason, and any bytes the receiver wrote back (none is normal).
func Deliver(ctx context.Context, path string, line []byte, settle time.Duration) (Verdict, string, []byte) {
	if settle <= 0 {
		settle = 5 * time.Second
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return Unknown, "connect failed: " + err.Error(), nil
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(settle))
	n, err := conn.Write(line)
	if err != nil {
		if n < len(line) {
			return Refused, fmt.Sprintf("receiver closed while the frame was being written (%d of %d bytes): %v", n, len(line), err), nil
		}
		return Unknown, "write failed after the full frame: " + err.Error(), nil
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	got, rerr := io.ReadAll(conn)
	switch {
	case rerr == nil && len(got) == 0:
		return Queued, fmt.Sprintf("frame written (%d bytes), receiver closed after EOF with no bytes; no per-message ack exists on this wire", len(line)), nil
	case rerr == nil:
		return Unknown, fmt.Sprintf("receiver wrote %d unexpected byte(s) back; no ack format is established", len(got)), got
	default:
		var ne net.Error
		if errors.As(rerr, &ne) && ne.Timeout() {
			return Queued, fmt.Sprintf("frame written (%d bytes); receiver held the connection open for %s", len(line), settle), got
		}
		return Unknown, "read after write failed: " + rerr.Error(), got
	}
}

// NewID returns a random RFC 4122 version-4 UUID string (crypto/rand), the
// msg_id shape the native sender uses.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
