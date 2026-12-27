package api

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	fleetv1 "github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1"
	"github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1/fleetv1connect"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type accessTestKeypair struct {
	kid string
	alg string
	rsa *rsa.PrivateKey
	ec  *ecdsa.PrivateKey
}

func newRSATestKey(t *testing.T, kid string) *accessTestKeypair {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &accessTestKeypair{kid: kid, alg: "RS256", rsa: priv}
}

func newECTestKey(t *testing.T, kid string) *accessTestKeypair {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &accessTestKeypair{kid: kid, alg: "ES256", ec: priv}
}

func (k *accessTestKeypair) jwk() jwkEntry {
	if k.alg == "ES256" {
		xb := k.ec.PublicKey.X.FillBytes(make([]byte, 32))
		yb := k.ec.PublicKey.Y.FillBytes(make([]byte, 32))
		return jwkEntry{
			Kid: k.kid,
			Kty: "EC",
			Use: "sig",
			Alg: "ES256",
			Crv: "P-256",
			X:   base64.RawURLEncoding.EncodeToString(xb),
			Y:   base64.RawURLEncoding.EncodeToString(yb),
		}
	}
	return jwkEntry{
		Kid: k.kid,
		Kty: "RSA",
		Use: "sig",
		Alg: "RS256",
		N:   base64.RawURLEncoding.EncodeToString(k.rsa.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.rsa.E)).Bytes()),
	}
}

func (k *accessTestKeypair) signJWT(t *testing.T, hdrOverride map[string]any, claims map[string]any) string {
	t.Helper()
	hdr := map[string]any{"alg": k.alg, "kid": k.kid, "typ": "JWT"}
	for hk, hv := range hdrOverride {
		hdr[hk] = hv
	}
	hb, err := json.Marshal(hdr)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb)
	sum := sha256.Sum256([]byte(input))

	var sig []byte
	switch hdr["alg"] {
	case "RS256":
		sig, err = rsa.SignPKCS1v15(rand.Reader, k.rsa, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
	case "ES256":
		r, s, err := ecdsa.Sign(rand.Reader, k.ec, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		sig = make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
	default:
		sig = []byte("unsigned")
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type testJWKSServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	keys    []jwkEntry
	fetches atomic.Int64
}

func newTestJWKSServer(t *testing.T, keys ...*accessTestKeypair) *testJWKSServer {
	t.Helper()
	j := &testJWKSServer{}
	for _, k := range keys {
		j.keys = append(j.keys, k.jwk())
	}
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j.fetches.Add(1)
		j.mu.Lock()
		entries := append([]jwkEntry(nil), j.keys...)
		j.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": entries})
	}))
	t.Cleanup(j.srv.Close)
	return j
}

func (j *testJWKSServer) setKeys(keys ...*accessTestKeypair) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.keys = j.keys[:0]
	for _, k := range keys {
		j.keys = append(j.keys, k.jwk())
	}
}

func TestParseAccessConfig(t *testing.T) {
	if cfg, err := ParseAccessConfig("", "", "", "", "", false); err != nil || cfg != nil {
		t.Fatalf("empty inputs: cfg=%+v err=%v, want nil, nil", cfg, err)
	}
	if _, err := ParseAccessConfig("", "example.cloudflareaccess.com", "", "", "", false); err == nil {
		t.Fatal("team domain without AUD must fail closed")
	}
	if _, err := ParseAccessConfig("aud-1", "", "", "", "", false); err == nil {
		t.Fatal("AUD without team domain or JWKS URL must fail closed")
	}
	if _, err := ParseAccessConfig("aud-1", "", "ftp://bad.example/jwks", "", "", false); err == nil {
		t.Fatal("bad jwks scheme must fail closed")
	}
	cfg, err := ParseAccessConfig("aud-1, aud-2", "example.cloudflareaccess.com", "", "cloud-1, cloud-edge-1", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.AUD) != 2 || len(cfg.TunnelHosts) != 1 || cfg.TunnelHosts[0] != "rpc.example.com" {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
}

func accessRig(t *testing.T, jwksURL string, opts ...func(*AccessConfig)) (*rig, *[]string) {
	t.Helper()
	r := rigWithHost(t, &fakeLauncher{res: agent.LaunchResult{State: "started"}}, chosen("node-2"))
	wt := StaticWhois{}
	for k, v := range whoisTable {
		wt[k] = v
	}
	wt["198.51.100.10"] = Node{Name: "cloud-1", Tags: []string{"tag:agent-host"}, IP: "198.51.100.10"}
	r.srv.Whois = wt
	r.store.hosts["cloud-1"] = model.Host{Hid: "cloud-1", RegistryName: "cloud-1", Tag: model.TagAgentHost, State: model.HostActive}
	r.store.snaps = append(r.store.snaps, model.HostSnapshot{Host: r.store.hosts["cloud-1"]})

	var logsMu sync.Mutex
	var logs []string
	r.srv.Logf = func(format string, args ...any) {
		logsMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logsMu.Unlock()
	}

	cfg := AccessConfig{
		AUD:           []string{"aud-example-api"},
		Issuer:        "https://example.cloudflareaccess.com",
		JWKSURL:       jwksURL,
		TunnelHosts:   []string{"rpc.example.com"},
		TunnelNodes:   []string{"cloud-1"},
		AllowLoopback: true,
		Now:           func() time.Time { return t0 },
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	av, err := NewAccessVerifier(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.srv.Access = av
	r.h = r.srv.Handler()
	return r, &logs
}

func (r *rig) doHeaders(method, path, remoteAddr string, headers map[string]string, body any) *httptest.ResponseRecorder {
	var rd *bytes.Reader
	switch v := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(v))
	case []byte:
		rd = bytes.NewReader(v)
	default:
		b, _ := json.Marshal(v)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return w
}

// TestAccessOffDoesNotReadJWT pins what "disabled" means: with no verifier a
// Cf-Access-Jwt-Assertion header is never examined and the caller keeps the
// identity of its tailnet node. With a verifier, the same request is refused.
func TestAccessOffDoesNotReadJWT(t *testing.T) {
	jwks := newTestJWKSServer(t, newRSATestKey(t, "kid-rsa-1"))
	r, _ := accessRig(t, jwks.srv.URL)
	hdrs := map[string]string{"Host": "rpc.example.com", "Cf-Access-Jwt-Assertion": "not.a.jwt"}

	if w := r.doHeaders("GET", "/v1/hosts", "198.51.100.10:41000", hdrs, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("verifier on, bad JWT: %d %q, want 401", w.Code, w.Body.String())
	}
	r.srv.Access = nil
	r.h = r.srv.Handler()
	if w := r.doHeaders("GET", "/v1/hosts", "198.51.100.10:41000", hdrs, nil); w.Code != http.StatusOK {
		t.Fatalf("verifier off, bad JWT: %d %q, want 200 under the node identity", w.Code, w.Body.String())
	}
}

func TestAccessVerifiesTunnelJWTAndPreservesDirectTailnet(t *testing.T) {
	rsaKey := newRSATestKey(t, "kid-rsa-1")
	ecKey := newECTestKey(t, "kid-ec-1")
	jwks := newTestJWKSServer(t, rsaKey, ecKey)
	r, logs := accessRig(t, jwks.srv.URL)

	// 1. Direct tailnet caller (node-1) without JWT keeps working untouched.
	if w := r.do("GET", "/v1/hosts", addrNode1, nil); w.Code != http.StatusOK {
		t.Fatalf("direct node-1 GET /v1/hosts: %d %q", w.Code, w.Body.String())
	}

	// 2. Direct tailnet heartbeat from cloud-1 (without tunnel headers) keeps working.
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "cloud-1", At: t0}
	if w := r.do("POST", "/v1/hosts/cloud-1/heartbeat", "198.51.100.10:41000", hb); w.Code != http.StatusOK {
		t.Fatalf("direct cloud-1 heartbeat: %d %q", w.Code, w.Body.String())
	}

	// 3. Valid RS256 service-token JWT through tunnel node cloud-1 succeeds and assigns cf-access tag:svc identity.
	validJWT := rsaKey.signJWT(t, nil, map[string]any{
		"aud":         []string{"aud-example-api"},
		"iss":         "https://example.cloudflareaccess.com",
		"exp":         t0.Add(10 * time.Minute).Unix(),
		"nbf":         t0.Add(-1 * time.Minute).Unix(),
		"common_name": "example-net-agent-client",
		"sub":         "svc-uuid-1",
	})
	tunnelHdrs := map[string]string{
		"Host":                    "rpc.example.com",
		"Cf-Connecting-Ip":        "203.0.113.5",
		"Cf-Ray":                  "abc123-SJC",
		"Cf-Access-Jwt-Assertion": validJWT,
	}
	if w := r.doHeaders("GET", "/v1/healthz", "198.51.100.10:41000", tunnelHdrs, nil); w.Code != http.StatusOK {
		t.Fatalf("tunnel healthz: %d %q", w.Code, w.Body.String())
	}
	if w := r.doHeaders("GET", "/v1/hosts", "198.51.100.10:41000", tunnelHdrs, nil); w.Code != http.StatusOK {
		t.Fatalf("tunnel /v1/hosts: %d %q", w.Code, w.Body.String())
	}

	// 4. Tunnel caller can place work via POST /v1/run, and holder uses cf-access principal (not cloud-1).
	if w := r.doHeaders("POST", "/v1/run", "198.51.100.10:41000", tunnelHdrs, runReq(func(m map[string]any) {
		m["holder"] = "ralph-1"
	})); w.Code != http.StatusCreated {
		t.Fatalf("tunnel POST /v1/run: %d %q", w.Code, w.Body.String())
	}
	if got := r.store.acquires[len(r.store.acquires)-1]; !strings.Contains(got, "|cf-access:example-net-agent-client/ralph-1|") {
		t.Fatalf("tunnel run holder = %q, want cf-access principal", got)
	}

	// 5. Tunnel caller CANNOT impersonate cloud-1 on host-write routes (authHost requires tag:agent-host).
	if w := r.doHeaders("POST", "/v1/hosts/cloud-1/heartbeat", "198.51.100.10:41000", tunnelHdrs, hb); w.Code != http.StatusForbidden {
		t.Fatalf("tunnel caller impersonated cloud-1 heartbeat: %d %q, want 403", w.Code, w.Body.String())
	}

	// 6. Valid ES256 JWT also verifies cleanly (JWKS cache hit too).
	ecJWT := ecKey.signJWT(t, nil, map[string]any{
		"aud":   "aud-example-api",
		"iss":   "https://example.cloudflareaccess.com",
		"exp":   t0.Add(10 * time.Minute).Unix(),
		"email": "operator@example.org",
	})
	if w := r.doHeaders("GET", "/v1/hosts", "198.51.100.10:41000", map[string]string{
		"Host":                    "rpc.example.com",
		"Cf-Access-Jwt-Assertion": ecJWT,
	}, nil); w.Code != http.StatusOK {
		t.Fatalf("ES256 tunnel /v1/hosts: %d %q", w.Code, w.Body.String())
	}
	if jwks.fetches.Load() != 1 {
		t.Fatalf("expected 1 JWKS fetch due to caching, got %d", jwks.fetches.Load())
	}

	// 7. Loopback cloudflared (no StaticWhois entry for 127.0.0.1) succeeds with valid JWT.
	if w := r.doHeaders("GET", "/v1/hosts", "127.0.0.1:41000", tunnelHdrs, nil); w.Code != http.StatusOK {
		t.Fatalf("loopback tunnel /v1/hosts: %d %q", w.Code, w.Body.String())
	}
	_ = logs
}

func TestAccessRedControlsRejectForgedExpiredWrongAUD(t *testing.T) {
	goodKey := newRSATestKey(t, "kid-good")
	attackerKey := newRSATestKey(t, "kid-good") // same kid, different private key!
	jwks := newTestJWKSServer(t, goodKey)
	r, logs := accessRig(t, jwks.srv.URL)

	baseClaims := func() map[string]any {
		return map[string]any{
			"aud":         []string{"aud-example-api"},
			"iss":         "https://example.cloudflareaccess.com",
			"exp":         t0.Add(10 * time.Minute).Unix(),
			"nbf":         t0.Add(-1 * time.Minute).Unix(),
			"common_name": "ralph",
		}
	}

	// Tamper payload of a valid signature.
	valid := goodKey.signJWT(t, nil, baseClaims())
	parts := strings.Split(valid, ".")
	tamperedPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"aud":["aud-example-api"],"iss":"https://example.cloudflareaccess.com","exp":9999999999,"common_name":"admin"}`))
	tamperedJWT := parts[0] + "." + tamperedPayload + "." + parts[2]

	wrongSigJWT := attackerKey.signJWT(t, nil, baseClaims())
	algNoneJWT := goodKey.signJWT(t, map[string]any{"alg": "none"}, baseClaims())
	algHS256JWT := goodKey.signJWT(t, map[string]any{"alg": "HS256"}, baseClaims())
	unknownKidJWT := goodKey.signJWT(t, map[string]any{"kid": "kid-unknown"}, baseClaims())

	expiredClaims := baseClaims()
	expiredClaims["exp"] = t0.Add(-2 * time.Minute).Unix()
	expiredJWT := goodKey.signJWT(t, nil, expiredClaims)

	futureClaims := baseClaims()
	futureClaims["nbf"] = t0.Add(5 * time.Minute).Unix()
	futureJWT := goodKey.signJWT(t, nil, futureClaims)

	wrongAUDClaims := baseClaims()
	wrongAUDClaims["aud"] = []string{"wrong-aud"}
	wrongAUDJWT := goodKey.signJWT(t, nil, wrongAUDClaims)

	wrongIssClaims := baseClaims()
	wrongIssClaims["iss"] = "https://evil.cloudflareaccess.com"
	wrongIssJWT := goodKey.signJWT(t, nil, wrongIssClaims)

	cases := []struct {
		name    string
		remote  string
		headers map[string]string
		want403 bool
	}{
		{"missing jwt with tunnel host", "198.51.100.10:41000", map[string]string{"Host": "rpc.example.com"}, false},
		{"missing jwt with Cf-Connecting-Ip", "198.51.100.10:41000", map[string]string{"Cf-Connecting-Ip": "1.2.3.4"}, false},
		{"missing jwt with Cf-Ray", "198.51.100.10:41000", map[string]string{"Cf-Ray": "xyz"}, false},
		{"malformed jwt", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": "not.a.jwt.with.dots"}, false},
		{"tampered payload", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": tamperedJWT}, false},
		{"forged signature", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": wrongSigJWT}, false},
		{"alg none", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": algNoneJWT}, false},
		{"alg HS256", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": algHS256JWT}, false},
		{"unknown kid", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": unknownKidJWT}, false},
		{"expired jwt", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": expiredJWT}, false},
		{"not yet valid jwt", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": futureJWT}, false},
		{"wrong aud", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": wrongAUDJWT}, true},
		{"wrong iss", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": wrongIssJWT}, true},
		{"non-tunnel node spoofing jwt", addrNode1, map[string]string{"Cf-Access-Jwt-Assertion": valid}, true},
		{"forged jwt from unknown non-loopback ip", addrNobody, map[string]string{"Cf-Access-Jwt-Assertion": wrongSigJWT}, false},
		{"valid jwt from unknown non-loopback ip", addrNobody, map[string]string{"Cf-Access-Jwt-Assertion": valid}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, rt := range []struct{ method, path string }{
				{"GET", "/v1/healthz"},
				{"GET", "/v1/hosts"},
				{"POST", "/v1/run"},
			} {
				var body any
				if rt.method == "POST" {
					body = runReq(nil)
				}
				w := r.doHeaders(rt.method, rt.path, tc.remote, tc.headers, body)
				if tc.want403 {
					if w.Code != http.StatusForbidden {
						t.Fatalf("%s %s: code %d %q, want 403", rt.method, rt.path, w.Code, w.Body.String())
					}
				} else if w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
					t.Fatalf("%s %s: code %d %q, want 401/403", rt.method, rt.path, w.Code, w.Body.String())
				}
				// Never leak raw JWT or secret in error responses.
				if jwt := tc.headers["Cf-Access-Jwt-Assertion"]; len(jwt) > 12 && strings.Contains(w.Body.String(), jwt) {
					t.Fatalf("error body leaked raw JWT")
				}
			}
			if len(r.store.calls()) != 0 {
				t.Fatalf("rejected access request mutated store: %v", r.store.calls())
			}
		})
	}
	for _, line := range *logs {
		if strings.Contains(line, valid) || strings.Contains(line, wrongSigJWT) {
			t.Fatalf("log leaked raw JWT: %q", line)
		}
	}
}

func TestAccessJWKSKeyRotationAndStrictTunnelNode(t *testing.T) {
	k1 := newRSATestKey(t, "kid-1")
	k2 := newRSATestKey(t, "kid-2")
	jwks := newTestJWKSServer(t, k1)

	cur := t0
	r, _ := accessRig(t, jwks.srv.URL, func(cfg *AccessConfig) {
		cfg.StrictTunnelNodes = true
		cfg.Now = func() time.Time { return cur }
	})

	// Strict tunnel node without JWT fails closed even without Cf-* headers.
	if w := r.do("GET", "/v1/hosts", "198.51.100.10:41000", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("strict tunnel node without JWT: %d %q, want 401", w.Code, w.Body.String())
	}

	// Prime cache with k1.
	jwt1 := k1.signJWT(t, nil, map[string]any{
		"aud": "aud-example-api", "iss": "https://example.cloudflareaccess.com",
		"exp": cur.Add(10 * time.Minute).Unix(), "common_name": "ralph",
	})
	if w := r.doHeaders("GET", "/v1/hosts", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": jwt1}, nil); w.Code != http.StatusOK {
		t.Fatalf("k1 JWT: %d %q", w.Code, w.Body.String())
	}

	// Rotate JWKS to k2 after cooldown.
	jwks.setKeys(k2)
	cur = cur.Add(15 * time.Second)
	jwt2 := k2.signJWT(t, nil, map[string]any{
		"aud": "aud-example-api", "iss": "https://example.cloudflareaccess.com",
		"exp": cur.Add(10 * time.Minute).Unix(), "common_name": "ralph",
	})
	if w := r.doHeaders("GET", "/v1/hosts", "198.51.100.10:41000", map[string]string{"Cf-Access-Jwt-Assertion": jwt2}, nil); w.Code != http.StatusOK {
		t.Fatalf("rotated k2 JWT: %d %q", w.Code, w.Body.String())
	}
}

func TestAccessEnforcedOnConnectAndGRPC(t *testing.T) {
	k1 := newRSATestKey(t, "kid-1")
	jwks := newTestJWKSServer(t, k1)
	r, _ := accessRig(t, jwks.srv.URL)

	ts := httptest.NewUnstartedServer(r.h)
	ts.Config.Protocols = H2CProtocols()
	ts.Start()
	t.Cleanup(ts.Close)

	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	h2cClient := &http.Client{Transport: &http.Transport{Protocols: p}}
	t.Cleanup(h2cClient.CloseIdleConnections)

	client := fleetv1connect.NewFleetServiceClient(h2cClient, ts.URL, connect.WithGRPC())

	// Forged JWT over h2c gRPC is rejected Unauthenticated.
	forgedReq := connect.NewRequest(&fleetv1.ListHostsRequest{})
	forgedReq.Header().Set("Host", "rpc.example.com")
	forgedReq.Header().Set("Cf-Access-Jwt-Assertion", "bad.jwt.sig")
	_, err := client.ListHosts(context.Background(), forgedReq)
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("forged JWT over gRPC: code=%v err=%v, want CodeUnauthenticated", connect.CodeOf(err), err)
	}

	// Valid JWT over h2c gRPC succeeds.
	validJWT := k1.signJWT(t, nil, map[string]any{
		"aud": "aud-example-api", "iss": "https://example.cloudflareaccess.com",
		"exp": t0.Add(10 * time.Minute).Unix(), "common_name": "ralph",
	})
	okReq := connect.NewRequest(&fleetv1.ListHostsRequest{})
	okReq.Header().Set("Cf-Access-Jwt-Assertion", validJWT)
	res, err := client.ListHosts(context.Background(), okReq)
	if err != nil {
		t.Fatalf("valid JWT over h2c gRPC: %v", err)
	}
	if len(res.Msg.GetHosts()) == 0 {
		t.Fatal("expected hosts in gRPC response")
	}
}
