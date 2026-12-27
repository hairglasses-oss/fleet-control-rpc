package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"unicode"
)

const (
	maxBody = 8 << 20

	envCFAccessID              = "CF_ACCESS_CLIENT_ID"
	envCFAccessSecret          = "CF_ACCESS_CLIENT_SECRET"
	cfAccessClientIDHeader     = "CF-Access-Client-Id"
	cfAccessClientSecretHeader = "CF-Access-Client-Secret"
)

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func (c *cli) cfAccessCreds(base string) (string, string, bool, *exitErr) {
	id := strings.TrimSpace(c.getenv(envCFAccessID))
	secret := strings.TrimSpace(c.getenv(envCFAccessSecret))
	u, err := url.Parse(base)
	if err != nil {
		return "", "", false, usageErr("bad controller URL %q", base)
	}
	isHTTPS := strings.EqualFold(u.Scheme, "https")
	isLoop := isLoopbackHost(u.Hostname())

	if c.cfAccessFromEnv {
		if !isHTTPS && !isLoop {
			return "", "", false, usageErr("--cf-access-from-env requires an https:// (or loopback) URL, got %q", base)
		}
		var missing []string
		if id == "" {
			missing = append(missing, envCFAccessID)
		}
		if secret == "" {
			missing = append(missing, envCFAccessSecret)
		}
		if len(missing) > 0 {
			return "", "", false, usageErr("--cf-access-from-env missing required env: %s", strings.Join(missing, ", "))
		}
		return id, secret, true, nil
	}

	if !isHTTPS && !isLoop {
		return "", "", false, nil
	}
	if id == "" && secret == "" {
		return "", "", false, nil
	}
	if id == "" {
		return "", "", false, usageErr("incomplete Cloudflare Access env: missing %s", envCFAccessID)
	}
	if secret == "" {
		return "", "", false, usageErr("incomplete Cloudflare Access env: missing %s", envCFAccessSecret)
	}
	return id, secret, true, nil
}

// reply is one controller answer with a 2xx status and a body that parsed as JSON.
type reply struct {
	status int
	body   []byte
}

// decode unmarshals the body into v. A body that is valid JSON but not the
// expected shape is UNKNOWN (exit 2), never a partial table.
func (r *reply) decode(v any) error {
	if err := json.Unmarshal(r.body, v); err != nil {
		return &exitErr{code: exitUnknown, msg: "fcp: UNKNOWN: reply is not the expected shape: " + err.Error()}
	}
	return nil
}

func pretty(b []byte) []byte {
	var out bytes.Buffer
	if json.Indent(&out, bytes.TrimSpace(b), "", "  ") != nil {
		return b
	}
	out.WriteByte('\n')
	return out.Bytes()
}

// emitJSON prints the raw body when --json is set and reports whether it did.
func (c *cli) emitJSON(r *reply) bool {
	if !c.json {
		return false
	}
	_, _ = c.stdout.Write(pretty(r.body))
	return true
}

func (c *cli) baseURL() (string, *exitErr) {
	u, err := url.Parse(c.url)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", usageErr("bad controller URL %q (want http://host:port)", c.url)
	}
	return strings.TrimRight(c.url, "/"), nil
}

func errText(body []byte) string {
	var e struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
		State  string `json:"state"`
	}
	if json.Unmarshal(body, &e) == nil {
		switch {
		case e.Error != "":
			return clean(e.Error)
		case e.Reason != "":
			// A declined placement answers 409 with a placement body, not an error field.
			if e.State != "" {
				return clean("placement " + e.State + ": " + e.Reason)
			}
			return clean(e.Reason)
		}
	}
	s := clean(strings.TrimSpace(string(body)))
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "..."
	}
	if s == "" {
		return "(empty body)"
	}
	return s
}

// clean drops control characters so a controller-supplied string cannot break a
// table row or drive the terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// call sends one request. A transport error, an unreadable body or a 2xx body that
// is not JSON is exit 2; a non-2xx status is exit 1 with the status and error text.
// With --json a non-2xx JSON body is also printed to stdout (a declined run carries
// its decision there).
func (c *cli) call(method, path string, q url.Values, body []byte) (*reply, error) {
	if c.grpc {
		return nil, usageErr("--grpc is not supported for this verb (supported: healthz, hosts, placements, placement, run)")
	}
	base, ue := c.baseURL()
	if ue != nil {
		return nil, ue
	}
	cfID, cfSecret, hasCF, ue := c.cfAccessCreds(base)
	if ue != nil {
		return nil, ue
	}
	full := base + path
	if len(q) > 0 {
		full += "?" + q.Encode()
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, full, rd)
	if err != nil {
		return nil, usageErr("bad request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if hasCF {
		req.Header.Set(cfAccessClientIDHeader, cfID)
		req.Header.Set(cfAccessClientSecretHeader, cfSecret)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, &exitErr{code: exitUnknown, msg: fmt.Sprintf("fcp: UNKNOWN: %s %s: %v", method, full, err)}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return nil, &exitErr{code: exitUnknown, msg: fmt.Sprintf("fcp: UNKNOWN: %s %s: unreadable body (status %d)", method, full, resp.StatusCode)}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if c.json && json.Valid(raw) {
			_, _ = c.stdout.Write(pretty(raw))
		}
		return nil, &exitErr{code: exitHTTP, msg: fmt.Sprintf("fcp: %s %s: controller returned %d %s: %s",
			method, path, resp.StatusCode, http.StatusText(resp.StatusCode), errText(raw))}
	}
	if !json.Valid(raw) {
		return nil, &exitErr{code: exitUnknown, msg: fmt.Sprintf("fcp: UNKNOWN: %s %s: status %d but the body is not JSON", method, full, resp.StatusCode)}
	}
	return &reply{status: resp.StatusCode, body: raw}, nil
}

func (c *cli) get(path string, q url.Values) (*reply, error) {
	return c.call(http.MethodGet, path, q, nil)
}

// mutate sends a state-changing request, or with dryLocal prints the method, URL and
// body it would send and returns a nil reply without touching the network.
func (c *cli) mutate(method, path string, v any, dryLocal bool) (*reply, error) {
	if c.grpc {
		return nil, usageErr("--grpc is not supported for this verb (supported: healthz, hosts, placements, placement, run)")
	}
	var body []byte
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, usageErr("cannot encode body: %v", err)
		}
		body = b
	}
	if dryLocal {
		base, ue := c.baseURL()
		if ue != nil {
			return nil, ue
		}
		_, _ = fmt.Fprintf(c.stdout, "dry-run-local: nothing sent\n%s %s%s\n", method, base, path)
		if body != nil {
			_, _ = c.stdout.Write(pretty(body))
		}
		return nil, nil
	}
	return c.call(method, path, nil, body)
}
