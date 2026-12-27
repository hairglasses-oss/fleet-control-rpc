package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

// mailboxRequest addresses only the host/session bound to this MCP process.
// The relay authenticates the host and checks the exact registered session.
func (m *Mesh) mailboxRequest(ctx context.Context, method, suffix string, payload any) (map[string]any, error) {
	sid, _ := m.selfIdentity()
	if sid == "" || strings.HasPrefix(sid, "cli:") {
		if proven, err := discover.ReplySender(m.Cfg.ProviderBindings, m.Cfg.Host); err == nil {
			sid = proven
		}
	}
	return m.mailboxRequestFor(ctx, sid, method, suffix, payload)
}

func (m *Mesh) mailboxRequestFor(ctx context.Context, sid, method, suffix string, payload any) (map[string]any, error) {
	if sid == "" || strings.ContainsAny(sid, "/\\\r\n") {
		return nil, errors.New("mailbox requires an exact registered session identity")
	}
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+m.Cfg.Listen+"/v1/mailbox/"+url.PathEscape(sid)+suffix, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := m.client()
	if suffix == "/ready" {
		strict := *client
		strict.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &strict
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mailbox transport: %w", err)
	}
	defer resp.Body.Close()
	// Do not echo a refusal body: it may contain a receipt capability.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mailbox refused: HTTP %d; no retry or identity substitution", resp.StatusCode)
	}
	var out map[string]any
	dec := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("invalid mailbox response: %w", err)
	}
	if out == nil {
		return nil, errors.New("invalid empty mailbox response")
	}
	return out, nil
}

func (m *Mesh) ReadInbox(ctx context.Context, cursor uint64) (map[string]any, error) {
	out, err := m.mailboxRequest(ctx, http.MethodGet, "?cursor="+strconv.FormatUint(cursor, 10), nil)
	if err != nil {
		return nil, err
	}
	if out["schema"] != "fleet.mailbox.v1" {
		return nil, errors.New("unsupported mailbox response schema")
	}
	return out, nil
}

func (m *Mesh) mailboxAction(ctx context.Context, action, messageID, receipt, body string) (map[string]any, error) {
	if messageID == "" || receipt == "" {
		return nil, errors.New("message_id and the inbox receipt are required")
	}
	if action == "reply" && strings.TrimSpace(body) == "" {
		return nil, errors.New("reply body is required")
	}
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	payload := map[string]any{"message_id": messageID, "receipt": receipt, "observed_at": now.UTC().Format(time.RFC3339Nano)}
	if action == "reply" {
		payload["body"] = body
	}
	return m.mailboxRequest(ctx, http.MethodPost, "/"+action, payload)
}

func (m *Mesh) AckMessage(ctx context.Context, messageID, receipt string) (map[string]any, error) {
	return m.mailboxAction(ctx, "ack", messageID, receipt, "")
}

func (m *Mesh) ReplyMessage(ctx context.Context, messageID, receipt, body string) (map[string]any, error) {
	return m.mailboxAction(ctx, "reply", messageID, receipt, body)
}

func decodeMailboxArgs(raw json.RawMessage, dest any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected one argument object")
	}
	return nil
}

func (m *Mesh) mailboxTools() []Tool {
	tools := []Tool{
		{Name: "fleet_handoff_verify", Description: "Verify exact recovery bindings through installed hg-provider-handoff and its existing fleet monitor. Writes a new private receipt; launches or stops nothing. Owner exit is preserved; successful observation does not prove task completion.", InputSchema: json.RawMessage(`{"type":"object","required":["plan","bindings","output"],"properties":{"plan":{"type":"string"},"bindings":{"type":"string"},"output":{"type":"string"}},"additionalProperties":false}`), Annotations: &Annotations{ReadOnlyHint: false, IdempotentHint: false}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a struct {
				Plan     string `json:"plan"`
				Bindings string `json:"bindings"`
				Output   string `json:"output"`
			}
			if err := decodeMailboxArgs(raw, &a); err != nil {
				return nil, err
			}
			return HandoffVerify(ctx, a.Plan, a.Bindings, a.Output)
		}},
		{Name: "fleet_messaging_capabilities", Description: "Read this build’s Claude/Codex/AGY/Cline messaging contract and owner boundaries. This is not runtime deployment proof; mailbox registration and host authorization are separately required.", InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`), Annotations: &Annotations{ReadOnlyHint: true, IdempotentHint: true}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a struct{}
			if err := decodeMailboxArgs(raw, &a); err != nil {
				return nil, err
			}
			return relay.Capabilities(), nil
		}},
		{Name: "fleet_read_inbox", Description: "Read this registered session's durable inbox for Claude, Codex, AGY or Cline. Cursor is explicit; reading does not acknowledge or wake a provider. Persist next_cursor only after processing all returned messages. Receipt tokens are private capabilities, not content to forward.", InputSchema: json.RawMessage(`{"type":"object","properties":{"cursor":{"type":"integer","minimum":0}},"additionalProperties":false}`), Annotations: &Annotations{ReadOnlyHint: true, IdempotentHint: true}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a struct {
				Cursor uint64 `json:"cursor"`
			}
			if err := decodeMailboxArgs(raw, &a); err != nil {
				return nil, err
			}
			return m.ReadInbox(ctx, a.Cursor)
		}},
		{Name: "fleet_ack_message", Description: "Acknowledge observation of one durable inbox message using its receipt. This proves explicit acknowledgment, not task completion or a reply. Bound to this MCP session; cannot acknowledge for another session.", InputSchema: json.RawMessage(`{"type":"object","required":["message_id","receipt"],"properties":{"message_id":{"type":"string"},"receipt":{"type":"string"}},"additionalProperties":false}`), Annotations: &Annotations{ReadOnlyHint: false, IdempotentHint: true}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a struct {
				MessageID string `json:"message_id"`
				Receipt   string `json:"receipt"`
			}
			if err := decodeMailboxArgs(raw, &a); err != nil {
				return nil, err
			}
			return m.AckMessage(ctx, a.MessageID, a.Receipt)
		}},
		{Name: "fleet_reply_message", Description: "Reply to the original sender of a durable inbox message using its receipt. The relay owns destination/correlation and prevents duplicate reply dispatch. ACCEPTED is durable storage, not native wake or delivery. An ambiguous reply dispatch must be reconciled, never retried blindly.", InputSchema: json.RawMessage(`{"type":"object","required":["message_id","receipt","body"],"properties":{"message_id":{"type":"string"},"receipt":{"type":"string"},"body":{"type":"string"}},"additionalProperties":false}`), Annotations: &Annotations{ReadOnlyHint: false, IdempotentHint: false}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a struct {
				MessageID string `json:"message_id"`
				Receipt   string `json:"receipt"`
				Body      string `json:"body"`
			}
			if err := decodeMailboxArgs(raw, &a); err != nil {
				return nil, err
			}
			return m.ReplyMessage(ctx, a.MessageID, a.Receipt, a.Body)
		}},
	}
	return append(tools, m.collabTools()...)
}
