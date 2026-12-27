package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
)

// maxBody bounds how much of a response body the client reads.
var maxBody int64 = 4 << 20

// Client talks to the controller's /v1 API. Auth is the tailnet (tailscale
// whois on the controller side); no token is carried.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// send performs one JSON request and returns the status and a bounded body.
func (c *Client) send(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, b, nil
}

func (c *Client) sendJSON(ctx context.Context, method, path string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("agent: encode %s %s: %w", method, path, err)
	}
	status, resp, err := c.send(ctx, method, path, body)
	if err != nil {
		return fmt.Errorf("agent: %s %s: %w", method, path, err)
	}
	if status < 200 || status > 299 {
		head := resp
		if len(head) > 200 {
			head = head[:200]
		}
		return fmt.Errorf("agent: %s %s: status %d: %s", method, path, status, head)
	}
	return nil
}

// PutHost publishes the probe report (PUT /v1/hosts/{hid}).
func (c *Client) PutHost(ctx context.Context, h HostReport) error {
	if h.Schema != SchemaHost {
		return fmt.Errorf("agent: host report schema %q, want %q", h.Schema, SchemaHost)
	}
	if h.Hid == "" {
		return errors.New("agent: host report has empty hid")
	}
	return c.sendJSON(ctx, http.MethodPut, "/v1/hosts/"+url.PathEscape(h.Hid), h)
}

// Heartbeat posts the unit list (POST /v1/hosts/{hid}/heartbeat).
func (c *Client) Heartbeat(ctx context.Context, hb Heartbeat) error {
	if hb.Schema != SchemaHeartbeat {
		return fmt.Errorf("agent: heartbeat schema %q, want %q", hb.Schema, SchemaHeartbeat)
	}
	if hb.Hid == "" {
		return errors.New("agent: heartbeat has empty hid")
	}
	return c.sendJSON(ctx, http.MethodPost, "/v1/hosts/"+url.PathEscape(hb.Hid)+"/heartbeat", hb)
}

// PostSpend submits one provider spend report (POST /v1/hosts/{hid}/spend);
// the controller answers 204 on acceptance or on an idempotent no-op.
func (c *Client) PostSpend(ctx context.Context, hid string, r accounting.Report) error {
	if hid == "" {
		return errors.New("agent: spend report has empty hid")
	}
	return c.sendJSON(ctx, http.MethodPost, "/v1/hosts/"+url.PathEscape(hid)+"/spend", r)
}

// GetServices fetches /v1/services; a 503 returns the body and status, not an error.
func (c *Client) GetServices(ctx context.Context) (Services, int, error) {
	status, body, err := c.send(ctx, http.MethodGet, "/v1/services", nil)
	if err != nil {
		if status == 0 {
			return Services{}, 0, fmt.Errorf("agent: GET /v1/services: %w", err)
		}
		return Services{}, status, fmt.Errorf("agent: GET /v1/services: read body: %w", err)
	}
	switch status {
	case http.StatusOK:
		var svc Services
		if err := json.Unmarshal(body, &svc); err != nil {
			return Services{}, status, fmt.Errorf("agent: GET /v1/services: decode: %w", err)
		}
		if svc.Schema != SchemaServices {
			return Services{}, status, fmt.Errorf("agent: GET /v1/services: schema %q, want %q", svc.Schema, SchemaServices)
		}
		return svc, status, nil
	case http.StatusServiceUnavailable:
		var svc Services
		if err := json.Unmarshal(body, &svc); err != nil {
			svc = Services{}
		}
		return svc, status, nil
	default:
		return Services{}, status, fmt.Errorf("agent: GET /v1/services: status %d", status)
	}
}

// Mirror keeps /run/fleet/services.json (or Path) equal to the last good
// /v1/services body and records MirrorState beside it (Path + ".state").
type Mirror struct {
	Path string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (m *Mirror) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Apply writes the body atomically on status 200 with a valid schema; on 503
// or any error it keeps the last good file and records stale_since.
func (m *Mirror) Apply(svc Services, status int, fetchErr error) (MirrorState, error) {
	if m.Path == "" {
		return MirrorState{}, errors.New("agent: mirror path is empty")
	}
	statePath := m.Path + ".state"
	var st MirrorState
	if b, err := os.ReadFile(statePath); err == nil {
		if json.Unmarshal(b, &st) != nil {
			st = MirrorState{}
		}
	}
	now := m.now()

	reason := ""
	switch {
	case fetchErr != nil:
		reason = fetchErr.Error()
	case status != http.StatusOK:
		reason = fmt.Sprintf("services unavailable: status %d", status)
	case svc.Schema != SchemaServices:
		reason = fmt.Sprintf("services schema %q, want %q", svc.Schema, SchemaServices)
	case svc.GeneratedAt == nil:
		reason = "services generated_at is null"
	}

	st.LastStatus = status
	if reason == "" {
		body, err := json.MarshalIndent(svc, "", "  ")
		if err != nil {
			return st, fmt.Errorf("agent: encode services: %w", err)
		}
		if err := writeAtomic(m.Path, append(body, '\n')); err != nil {
			return st, err
		}
		t := now
		st.LastGoodAt = &t
		st.ServicesStaleFrom = nil
		st.LastError = ""
	} else {
		st.LastError = reason
		if st.ServicesStaleFrom == nil {
			t := now
			st.ServicesStaleFrom = &t
		}
	}

	sb, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return st, fmt.Errorf("agent: encode mirror state: %w", err)
	}
	if err := writeAtomic(statePath, append(sb, '\n')); err != nil {
		return st, err
	}
	return st, nil
}

// writeAtomic writes data to a temp file in the same directory and renames it
// over path with mode 0644. It never creates the parent directory.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("agent: write %s: %w", path, err)
	}
	tmp := f.Name()
	fail := func(err error) error {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("agent: write %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Chmod(0o644); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("agent: write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("agent: write %s: %w", path, err)
	}
	return nil
}

// HeartbeatReceipts requires explicit per-receipt acknowledgements. A legacy
// controller's generic 2xx cannot cause a new agent to discard its durable spool.
// HTTPStatusError is a reply outside 2xx: the controller answered, with Code.
// Detail is the head of the reply body (at most 200 bytes): the controller's
// own reason, such as "node X is not host Y: name mismatch".
type HTTPStatusError struct {
	Op     string
	Code   int
	Detail string
}

func (e *HTTPStatusError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("%s status %d", e.Op, e.Code)
	}
	return fmt.Sprintf("%s status %d: %s", e.Op, e.Code, e.Detail)
}

// replyHead is the first 200 bytes of a reply body on one line, for an error.
func replyHead(resp []byte) string {
	if len(resp) > 200 {
		resp = resp[:200]
	}
	return strings.Join(strings.Fields(string(resp)), " ")
}

func (c *Client) HeartbeatReceipts(ctx context.Context, hb Heartbeat) ([]string, error) {
	if hb.Schema != SchemaHeartbeat || hb.Hid == "" {
		return nil, errors.New("invalid heartbeat")
	}
	body, err := json.Marshal(hb)
	if err != nil {
		return nil, err
	}
	status, resp, err := c.send(ctx, http.MethodPost, "/v1/hosts/"+url.PathEscape(hb.Hid)+"/heartbeat", body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return nil, &HTTPStatusError{Op: "heartbeat", Code: status, Detail: replyHead(resp)}
	}
	var reply struct {
		Acknowledged []string `json:"job_exit_acknowledged"`
	}
	if len(resp) > 0 {
		if err := json.Unmarshal(resp, &reply); err != nil {
			return nil, errors.New("invalid heartbeat acknowledgement")
		}
	}
	return reply.Acknowledged, nil
}
