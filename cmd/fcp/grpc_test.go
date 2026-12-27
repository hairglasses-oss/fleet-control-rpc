package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/api"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

type fcpFakeLauncher struct{}

func (fcpFakeLauncher) Launch(_ context.Context, _ model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	return agent.LaunchResult{
		Schema:    agent.SchemaLaunch,
		Unit:      "u-" + spec.PlacementID,
		State:     "started",
		StartedAt: t0,
	}, nil
}

func (fcpFakeLauncher) Stop(context.Context, model.Host, string, string) error { return nil }

type fcpFakePlacer struct {
	chosen string
	reason string
}

func (p fcpFakePlacer) Decide(_ []model.HostSnapshot, _ model.Request, _ time.Time) model.Decision {
	if p.chosen == "" {
		return model.Decision{Reason: p.reason}
	}
	return model.Decision{Chosen: p.chosen}
}

func startH2CController(t *testing.T, placer api.Placer, access *api.AccessVerifier) string {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "controller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, rh := range []model.RegistryHost{
		{Hid: "node-1", RegistryName: "studio-host", Platform: "linux", Scope: "studio", OwnerClass: "first-party"},
		{Hid: "node-2", RegistryName: "studio-host-2", Platform: "linux", Scope: "studio", OwnerClass: "first-party"},
	} {
		if err := st.EnsureHost(ctx, rh, t0); err != nil {
			t.Fatal(err)
		}
		if err := st.ApplyHostReport(ctx, agent.HostReport{
			Schema: agent.SchemaHost,
			Hid:    rh.Hid,
			Tag:    model.TagAgentHost,
			Report: probe.Report{
				Schema:     probe.Schema,
				Host:       rh.RegistryName,
				ObservedAt: t0,
				Seats:      probe.Seats{Count: 4, State: probe.StateObserved},
			},
		}, t0); err != nil {
			t.Fatal(err)
		}
		if err := st.SetHostState(ctx, rh.Hid, model.HostActive, "test", t0); err != nil {
			t.Fatal(err)
		}
	}
	srv := &api.Server{
		Store:    st,
		Launcher: fcpFakeLauncher{},
		Placer:   placer,
		Whois:    api.StaticWhois{"127.0.0.1": {Name: "studio-host-2", Tags: []string{"tag:" + model.TagAgentHost}, IP: "127.0.0.1"}},
		Access:   access,
		Now:      func() time.Time { return t0 },
		Flag:     func() bool { return true },
	}
	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Config.Protocols = api.H2CProtocols()
	ts.Start()
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestFCPFleetServiceHTTPTwinOverH2C(t *testing.T) {
	url := startH2CController(t, fcpFakePlacer{chosen: "node-2"}, nil)

	// 1. Healthz parity (--grpc vs HTTP).
	code, grpcOut, grpcErr := execCLI(t, url, nil, "--grpc", "--json", "healthz")
	if code != 0 {
		t.Fatalf("grpc healthz failed: code=%d err=%q", code, grpcErr)
	}
	code, httpOut, httpErr := execCLI(t, url, nil, "--json", "healthz")
	if code != 0 {
		t.Fatalf("http healthz failed: code=%d err=%q", code, httpErr)
	}
	jsonEq(t, grpcOut, httpOut)

	// 2. Hosts parity (--grpc vs HTTP: schema, generated_at, and every host row match).
	code, grpcOut, grpcErr = execCLI(t, url, nil, "--grpc", "--json", "hosts")
	if code != 0 {
		t.Fatalf("grpc hosts failed: code=%d err=%q", code, grpcErr)
	}
	code, httpOut, httpErr = execCLI(t, url, nil, "--json", "hosts")
	if code != 0 {
		t.Fatalf("http hosts failed: code=%d err=%q", code, httpErr)
	}
	var gHosts, hHosts map[string]any
	if err := json.Unmarshal([]byte(grpcOut), &gHosts); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(httpOut), &hHosts); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"schema", "generated_at", "hosts"} {
		if !reflect.DeepEqual(gHosts[k], hHosts[k]) {
			t.Fatalf("hosts %s mismatch:\ngrpc=%v\nhttp=%v", k, gHosts[k], hHosts[k])
		}
	}

	// Table rendering also works for healthz and hosts over --grpc.
	code, tbl, errOut := execCLI(t, url, nil, "--grpc", "hosts")
	if code != 0 || !strings.Contains(tbl, "node-1") || !strings.Contains(tbl, "node-2") {
		t.Fatalf("grpc hosts table: code=%d out=%q err=%q", code, tbl, errOut)
	}

	// 3. Run over --grpc creates a placement, then GetPlacement & ListPlacements read it via both gRPC and HTTP.
	code, runOut, runErr := execCLI(t, url, nil, "--grpc", "--json", "run", "--kind", "job", "--classes", "cpu=std+", "--holder", "fcp-grpc", "--", "true")
	if code != 0 {
		t.Fatalf("grpc run failed: code=%d out=%q err=%q", code, runOut, runErr)
	}
	var pl map[string]any
	if err := json.Unmarshal([]byte(runOut), &pl); err != nil {
		t.Fatal(err)
	}
	pid, _ := pl["placement_id"].(string)
	if pid == "" {
		t.Fatalf("missing placement_id in grpc run output: %s", runOut)
	}

	code, gpGRPC, errOut := execCLI(t, url, nil, "--grpc", "--json", "placement", pid)
	if code != 0 {
		t.Fatalf("grpc placement failed: code=%d err=%q", code, errOut)
	}
	code, gpHTTP, errOut := execCLI(t, url, nil, "--json", "placement", pid)
	if code != 0 {
		t.Fatalf("http placement failed: code=%d err=%q", code, errOut)
	}
	jsonEq(t, gpGRPC, gpHTTP)

	code, lpGRPC, errOut := execCLI(t, url, nil, "--grpc", "--json", "placements", "--state", "RUNNING", "--limit", "5")
	if code != 0 {
		t.Fatalf("grpc placements failed: code=%d err=%q", code, errOut)
	}
	code, lpHTTP, errOut := execCLI(t, url, nil, "--json", "placements", "--state", "RUNNING", "--limit", "5")
	if code != 0 {
		t.Fatalf("http placements failed: code=%d err=%q", code, errOut)
	}
	jsonEq(t, lpGRPC, lpHTTP)
}

func TestFCPGRPCErrorsAndUsageGuards(t *testing.T) {
	url := startH2CController(t, fcpFakePlacer{reason: "no eligible host"}, nil)

	// Not found placement -> exit 1.
	code, _, errOut := execCLI(t, url, nil, "--grpc", "placement", "missing-id")
	if code != exitHTTP || !strings.Contains(errOut, "not found") {
		t.Fatalf("grpc missing placement: code=%d err=%q, want exit 1", code, errOut)
	}

	// Declined run -> prints JSON with --json and exits 1.
	code, out, errOut := execCLI(t, url, nil, "--grpc", "--json", "run", "--kind", "job", "--classes", "cpu=std+", "--", "true")
	if code != exitHTTP || !strings.Contains(out, "no eligible host") || !strings.Contains(errOut, "FailedPrecondition") && !strings.Contains(errOut, "409") {
		t.Fatalf("grpc declined run: code=%d out=%q err=%q", code, out, errOut)
	}

	// Unsupported verbs fail closed exit 64 (before and after verb).
	for _, args := range [][]string{
		{"--grpc", "fleet"},
		{"fleet", "--grpc"},
		{"drain", "node-1", "--grpc"},
		{"autonext", "--grpc"},
		{"--grpc", "halt"},
	} {
		if code, _, errOut := execCLI(t, url, nil, args...); code != exitUsage || !strings.Contains(errOut, "--grpc is not supported") {
			t.Errorf("%v: code=%d err=%q, want exit 64", args, code, errOut)
		}
	}

	// Dry-run-local on gRPC run sends nothing.
	code, out, errOut = execCLI(t, url, nil, "--grpc", "run", "--kind", "job", "--classes", "cpu=std+", "--dry-run-local", "--", "true")
	if code != 0 || !strings.Contains(out, "gRPC ") || !strings.Contains(out, "/fleet.v1.FleetService/Run") {
		t.Fatalf("grpc dry-run-local: code=%d out=%q err=%q", code, out, errOut)
	}

	// Transport failure -> exit 2 UNKNOWN.
	if code, _, errOut := execCLI(t, "http://127.0.0.1:1", nil, "--grpc", "healthz"); code != exitUnknown || !strings.Contains(errOut, "UNKNOWN") {
		t.Fatalf("grpc connection refused: code=%d err=%q, want exit 2", code, errOut)
	}
}

func TestFCPCFAccessHeadersAndRedControls(t *testing.T) {
	const testID = "cf-id-abc"
	const testSecret = "super-secret-do-not-leak-value"

	// 1. HTTPS TLS server simulating rpc.example.com Access gate.
	var mu sync.Mutex
	var gotIDs, gotSecrets []string
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotIDs = append(gotIDs, r.Header.Get("CF-Access-Client-Id"))
		gotSecrets = append(gotSecrets, r.Header.Get("CF-Access-Client-Secret"))
		mu.Unlock()
		if r.Header.Get("CF-Access-Client-Id") != testID || r.Header.Get("CF-Access-Client-Secret") != testSecret {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"forbidden"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"now":"2026-11-13T19:00:00Z"}`))
	}))
	t.Cleanup(tlsSrv.Close)

	runWithTLS := func(env map[string]string, args ...string) (int, string, string) {
		var o, e bytes.Buffer
		fullArgs := append([]string{"--url", tlsSrv.URL}, args...)
		code := runAt(fullArgs, &o, &e, func(k string) string { return env[k] }, func() time.Time { return t0 }, tlsSrv.Client())
		return code, o.String(), e.String()
	}

	env := map[string]string{
		"CF_ACCESS_CLIENT_ID":     testID,
		"CF_ACCESS_CLIENT_SECRET": testSecret,
	}

	// Without token -> 403 -> exit 1.
	if code, _, _ := runWithTLS(nil, "healthz"); code != exitHTTP {
		t.Fatalf("HTTPS without service token: code=%d want 1", code)
	}

	// With injected env -> headers sent -> exit 0.
	if code, _, errOut := runWithTLS(env, "healthz"); code != 0 {
		t.Fatalf("HTTPS with injected CF Access env: code=%d err=%q", code, errOut)
	}

	// With --cf-access-from-env -> headers sent -> exit 0.
	if code, _, errOut := runWithTLS(env, "--cf-access-from-env", "healthz"); code != 0 {
		t.Fatalf("HTTPS with --cf-access-from-env: code=%d err=%q", code, errOut)
	}

	mu.Lock()
	if len(gotIDs) != 3 || gotIDs[1] != testID || gotSecrets[1] != testSecret || gotIDs[2] != testID || gotSecrets[2] != testSecret {
		t.Fatalf("unexpected CF Access headers observed: ids=%v", gotIDs)
	}
	mu.Unlock()

	// Red control: --cf-access-from-env missing env vars fails closed exit 64, sends nothing, never leaks secret.
	for _, badEnv := range []map[string]string{
		nil,
		{"CF_ACCESS_CLIENT_ID": testID},
		{"CF_ACCESS_CLIENT_SECRET": testSecret},
	} {
		code, out, errOut := runWithTLS(badEnv, "--cf-access-from-env", "healthz")
		if code != exitUsage || out != "" || strings.Contains(errOut, testSecret) {
			t.Fatalf("badEnv=%v: code=%d out=%q err=%q", badEnv, code, out, errOut)
		}
	}

	// Red control: partial env without --cf-access-from-env on HTTPS fails closed exit 64.
	if code, _, errOut := runWithTLS(map[string]string{"CF_ACCESS_CLIENT_ID": testID}, "healthz"); code != exitUsage || !strings.Contains(errOut, "CF_ACCESS_CLIENT_SECRET") {
		t.Fatalf("partial env on HTTPS: code=%d err=%q", code, errOut)
	}

	// Red control: --cf-access-from-env on non-HTTPS non-loopback URL fails closed exit 64 without sending secret.
	if code, _, errOut := execCLI(t, "http://192.0.2.10:8080", env, "--cf-access-from-env", "healthz"); code != exitUsage || strings.Contains(errOut, testSecret) {
		t.Fatalf("non-HTTPS --cf-access-from-env: code=%d err=%q", code, errOut)
	}

	// Red control: dry-run-local must never print secret bytes.
	if code, out, errOut := runWithTLS(env, "--cf-access-from-env", "run", "--kind", "job", "--classes", "cpu=std+", "--dry-run-local", "--", "true"); code != 0 || strings.Contains(out, testSecret) || strings.Contains(errOut, testSecret) {
		t.Fatalf("dry-run-local leaked secret or failed: code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestFCPHTTPSWithRealControllerAndCFAccessEdgeProxy(t *testing.T) {
	// End-to-end test: fcp (HTTPS + CF-Access service token + --grpc) -> simulated CF Access edge ->
	// origin api.Server verifying Cf-Access-Jwt-Assertion -> FleetService.ListHosts over HTTP/2!
	const clientID = "svc-id"
	const clientSecret = "svc-secret-never-log"

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jwk := map[string]any{
			"keys": []map[string]any{{
				"kid": "k1",
				"kty": "RSA",
				"use": "sig",
				"alg": "RS256",
				"n":   base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.E)).Bytes()),
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jwk)
	}))
	t.Cleanup(jwksSrv.Close)

	verifier, err := api.NewAccessVerifier(api.AccessConfig{
		AUD:           []string{"aud-api"},
		Issuer:        "https://example.cloudflareaccess.com",
		JWKSURL:       jwksSrv.URL,
		TunnelHosts:   []string{"rpc.example.com"},
		AllowLoopback: true,
		Now:           func() time.Time { return t0 },
	})
	if err != nil {
		t.Fatal(err)
	}

	originURL := startH2CController(t, fcpFakePlacer{chosen: "node-2"}, verifier)

	// Mint valid CF Access JWT for the service token.
	hb, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	pb, _ := json.Marshal(map[string]any{
		"aud":         []string{"aud-api"},
		"iss":         "https://example.cloudflareaccess.com",
		"exp":         t0.Add(10 * time.Minute).Unix(),
		"common_name": "example-net-agent-client",
	})
	input := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	jwt := input + "." + base64.RawURLEncoding.EncodeToString(sig)

	// Simulated CF Access edge (HTTP/2 TLS) forwarding to originURL via h2c ReverseProxy.
	originTarget, err := url.Parse(originURL)
	if err != nil {
		t.Fatal(err)
	}
	h2cProto := new(http.Protocols)
	h2cProto.SetUnencryptedHTTP2(true)
	rp := httputil.NewSingleHostReverseProxy(originTarget)
	rp.Transport = &http.Transport{Protocols: h2cProto}
	origDirector := rp.Director
	rp.Director = func(r *http.Request) {
		origDirector(r)
		r.Host = "rpc.example.com"
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set("Cf-Connecting-Ip", "203.0.113.9")
	}

	edge := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("CF-Access-Client-Id") != clientID || r.Header.Get("CF-Access-Client-Secret") != clientSecret {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"access denied"}`))
			return
		}
		rp.ServeHTTP(w, r)
	}))
	edge.EnableHTTP2 = true
	edge.StartTLS()
	t.Cleanup(edge.Close)

	var o, e bytes.Buffer
	env := map[string]string{
		"CF_ACCESS_CLIENT_ID":     clientID,
		"CF_ACCESS_CLIENT_SECRET": clientSecret,
	}
	code := runAt(
		[]string{"--url", edge.URL, "--cf-access-from-env", "--grpc", "--json", "hosts"},
		&o, &e, func(k string) string { return env[k] }, func() time.Time { return t0 }, edge.Client(),
	)
	if code != 0 || !strings.Contains(o.String(), "studio-host-2") {
		t.Fatalf("fcp --grpc via Access edge: code=%d out=%q err=%q", code, o.String(), e.String())
	}
	if strings.Contains(o.String(), clientSecret) || strings.Contains(e.String(), clientSecret) {
		t.Fatal("secret leaked in output")
	}
}
