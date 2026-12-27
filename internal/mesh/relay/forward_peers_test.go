package relay

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// peerRelay is a stand-in for a remote relay: it answers POST /v1/inbox/* with
// QUEUED and counts the hits it received.
func peerRelay(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/v1/inbox/") {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(Result{Verdict: "QUEUED", ToSession: strings.TrimPrefix(req.URL.Path, "/v1/inbox/")})
			return
		}
		http.NotFound(w, req)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// controllerHosts serves GET /v1/hosts with one entry per (hid, tailnet_ip).
func controllerHosts(t *testing.T, entries ...[2]string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1/hosts" {
			http.NotFound(w, req)
			return
		}
		gets.Add(1)
		hosts := []map[string]any{}
		for _, e := range entries {
			hosts = append(hosts, map[string]any{"excluded": false, "hid": e[0], "registry_name": e[0] + "-reg", "tailnet_ip": e[1]})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"schema": "fleet.hosts.v1", "hosts": hosts})
	}))
	t.Cleanup(srv.Close)
	return srv, &gets
}

func portOf(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, p, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// forwardRelay builds a relay whose own listen port equals the stand-in peer
// relay's port, which is the port the resolver appends to a controller IP.
// dev_loopback lets the controller list 127.0.0.1 for the stand-in peer.
func forwardRelay(t *testing.T, port, fcpURL string, peers map[string]string) *Relay {
	t.Helper()
	cfg := Config{
		Host:        "studio-host",
		Hid:         "node-1",
		Listen:      "198.51.100.1:" + port,
		AllowNodes:  []string{"x"},
		ReplyDir:    filepath.Join(t.TempDir(), "r"),
		FCPURL:      fcpURL,
		Peers:       peers,
		DevLoopback: true,
	}
	r, err := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// MESH-12 (a): a peer that is not in the static config resolves through the
// controller's /v1/hosts. Before the resolver this was "no peer named".
func TestForwardResolvesPeerViaController(t *testing.T) {
	peer, hits := peerRelay(t)
	ctl, gets := controllerHosts(t, [2]string{"node-2", "127.0.0.1"})
	r := forwardRelay(t, portOf(t, peer), ctl.URL, nil)
	res, code, err := r.Forward(context.Background(), "node-2", "sess1", Inbound{})
	if err != nil {
		t.Fatalf("Forward via controller: %v", err)
	}
	if code != http.StatusAccepted || res.Verdict != "QUEUED" || hits.Load() != 1 || gets.Load() != 1 {
		t.Fatalf("code=%d verdict=%q peer hits=%d controller gets=%d, want 202 QUEUED 1 1", code, res.Verdict, hits.Load(), gets.Load())
	}
}

// MESH-12 (b): the controller is down and the peer has a static entry.
func TestForwardControllerDownStaticEntryWorks(t *testing.T) {
	peer, hits := peerRelay(t)
	ctl, _ := controllerHosts(t)
	ctl.Close() // down
	r := forwardRelay(t, portOf(t, peer), ctl.URL, map[string]string{"node-2": strings.TrimPrefix(peer.URL, "http://")})
	_, code, err := r.Forward(context.Background(), "node-2", "sess1", Inbound{})
	if err != nil || code != http.StatusAccepted || hits.Load() != 1 {
		t.Fatalf("err=%v code=%d hits=%d, want nil 202 1", err, code, hits.Load())
	}
}

// MESH-12 (c): controller down and no static entry is an explicit error that
// names the peer; nothing is sent anywhere.
func TestForwardControllerDownNoStaticEntryErrors(t *testing.T) {
	peer, hits := peerRelay(t)
	ctl, _ := controllerHosts(t)
	ctl.Close()
	r := forwardRelay(t, portOf(t, peer), ctl.URL, map[string]string{"other": "198.51.100.9:7420"})
	_, _, err := r.Forward(context.Background(), "node-2", "sess1", Inbound{})
	if err == nil {
		t.Fatal("Forward succeeded with no static entry and a dead controller")
	}
	if !strings.Contains(err.Error(), `"node-2"`) || !strings.Contains(err.Error(), "controller") {
		t.Fatalf("error should name the peer and the controller: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("peer was contacted %d times on a failed resolve", hits.Load())
	}
}

// MESH-12 (d): a static entry overrides the controller; the controller is not
// even asked and the controller's address never receives the message.
func TestForwardStaticOverrideWins(t *testing.T) {
	real, realHits := peerRelay(t)
	decoy, decoyHits := peerRelay(t)
	// The controller points node-2 at the decoy's port on loopback.
	ctl, gets := controllerHosts(t, [2]string{"node-2", "127.0.0.1"})
	r := forwardRelay(t, portOf(t, decoy), ctl.URL, map[string]string{"node-2": strings.TrimPrefix(real.URL, "http://")})
	_, _, err := r.Forward(context.Background(), "node-2", "sess1", Inbound{})
	if err != nil {
		t.Fatal(err)
	}
	if realHits.Load() != 1 || decoyHits.Load() != 0 || gets.Load() != 0 {
		t.Fatalf("real=%d decoy=%d controller gets=%d, want 1 0 0", realHits.Load(), decoyHits.Load(), gets.Load())
	}
}
