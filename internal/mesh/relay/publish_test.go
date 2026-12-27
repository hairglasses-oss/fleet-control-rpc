package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

// The controller keys hosts by hid ("node-1") and requires body host == path
// hid; the relay is configured with its tailnet name ("studio-host"). Before
// the hid field every publish went to /v1/hosts/studio-host/sessions, which
// the controller can never resolve (node-1 and node-2 stayed sessions_stale).
func TestPublishUsesHidForPathAndBody(t *testing.T) {
	cases := []struct {
		name, host, hid, wantPath, wantHost string
	}{
		{"hid set", "studio-host", "node-1", "/v1/hosts/node-1/sessions", "node-1"},
		{"hid unset defaults to host", "node-2", "", "/v1/hosts/node-2/sessions", "node-2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			type got struct {
				method, path, host string
			}
			ch := make(chan got, 1)
			fcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body struct {
					Host string `json:"host"`
				}
				_ = json.NewDecoder(req.Body).Decode(&body)
				ch <- got{req.Method, req.URL.Path, body.Host}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer fcp.Close()
			cfg := Config{
				Host:        tc.host,
				Hid:         tc.hid,
				Listen:      "198.51.100.1:7420",
				AllowNodes:  []string{"x"},
				ReplyDir:    filepath.Join(t.TempDir(), "r"),
				FCPURL:      fcp.URL,
				DevLoopback: true,
			}
			r, err := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			// The discovered report carries the tailnet name, as discover does live.
			r.publish(context.Background(), discover.Report{Schema: discover.Schema, Host: tc.host})
			g := <-ch
			if g.method != http.MethodPut || g.path != tc.wantPath || g.host != tc.wantHost {
				t.Fatalf("publish = %s %s host=%q, want PUT %s host=%q", g.method, g.path, g.host, tc.wantPath, tc.wantHost)
			}
		})
	}
}

// A refused publish logs at WARN with the controller's reason, so a relay log
// says which authHost check failed without a manual curl.
func TestPublishWarnsWithControllerReason(t *testing.T) {
	const reason = "node studio-host is not host node-1: untagged (needs tag:agent-host)"
	fcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": reason})
	}))
	defer fcp.Close()
	var buf bytes.Buffer
	cfg := Config{
		Host: "studio-host", Hid: "node-1", Listen: "198.51.100.1:7420", AllowNodes: []string{"x"},
		ReplyDir: filepath.Join(t.TempDir(), "r"), FCPURL: fcp.URL, DevLoopback: true,
	}
	r, err := New(cfg, nil, slog.New(slog.NewJSONHandler(&buf, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.publish(context.Background(), discover.Report{Schema: discover.Schema, Host: "studio-host"})
	var line struct {
		Level  string `json:"level"`
		Status int    `json:"status"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line %q: %v", buf.String(), err)
	}
	if line.Level != "WARN" || line.Status != 403 || line.Reason != reason {
		t.Fatalf("log = %+v, want WARN 403 reason %q", line, reason)
	}
	if got := publishReason(strings.NewReader("<html>bad gateway</html>")); got != "<html>bad gateway</html>" {
		t.Fatalf("non-JSON body reason = %q", got)
	}
	if got := publishReason(strings.NewReader(strings.Repeat("x", 1000))); len(got) != 300 {
		t.Fatalf("reason not bounded: %d bytes", len(got))
	}
}

func TestConfigRejectsBadHid(t *testing.T) {
	for _, hid := range []string{"NODE-1", "node-1/../x", "ag 1", "node-1?x=1"} {
		c := Config{Host: "studio-host", Hid: hid, Listen: "198.51.100.1:7420", AllowNodes: []string{"x"}, ReplyDir: "/tmp/r"}
		if err := c.Validate(); err == nil {
			t.Errorf("hid %q accepted, want refusal", hid)
		}
	}
	c := Config{Host: "studio-host", Hid: "node-1", Listen: "198.51.100.1:7420", AllowNodes: []string{"x"}, ReplyDir: "/tmp/r"}
	if err := c.Validate(); err != nil {
		t.Fatalf("hid node-1 refused: %v", err)
	}
}
