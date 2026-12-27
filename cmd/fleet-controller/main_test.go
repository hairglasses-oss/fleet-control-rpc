package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	fleetv1 "github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1"
	"github.com/hairglasses-oss/fleet-control-rpc/gen/fleet/v1/fleetv1connect"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
)

// The flag gate is the whole safety story of the multi-host flag: with FCP_MULTIHOST unset or
// anything but "1", the controller must not open a store, read the registry or
// listen. run returns 0 and prints one line.
func TestRunExitsZeroWithoutFlag(t *testing.T) {
	for _, v := range []string{"", "true", "yes", " 1", "01", "0"} {
		t.Run("flag="+v, func(t *testing.T) {
			t.Setenv("FCP_MULTIHOST", v)
			dir := t.TempDir()
			out := filepath.Join(dir, "stdout")
			f, err := os.Create(out)
			if err != nil {
				t.Fatal(err)
			}
			// A db path inside the temp dir: it must NOT be created.
			rc := run([]string{"--db", filepath.Join(dir, "never.sqlite"), "--listen", "127.0.0.1:0"}, f, os.Stderr)
			f.Close()
			if rc != 0 {
				t.Fatalf("rc=%d want 0", rc)
			}
			b, _ := os.ReadFile(out)
			if !strings.Contains(string(b), "disabled, exiting 0") {
				t.Fatalf("stdout %q lacks the disabled line", b)
			}
			if _, err := os.Stat(filepath.Join(dir, "never.sqlite")); err == nil {
				t.Fatal("store was opened with the flag off")
			}
		})
	}
}

func TestRunUsageError(t *testing.T) {
	t.Setenv("FCP_MULTIHOST", "1")
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	if rc := run([]string{"--no-such-flag"}, devnull, devnull); rc != 64 {
		t.Fatalf("rc=%d want 64", rc)
	}
}

func TestDefaultStatePath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/x/state")
	if got := defaultStatePath(); got != "/x/state/fleet-control-rpc/controller.sqlite" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/srv/user")
	if got := defaultStatePath(); got != "/srv/user/.local/state/fleet-control-rpc/controller.sqlite" {
		t.Fatalf("got %q", got)
	}
}

// A bad -metrics-allow-cidrs (or its env fallback) is a startup error before
// anything is opened: fail closed, never ignored.
func TestRunBadMetricsCIDRs(t *testing.T) {
	t.Setenv("FCP_MULTIHOST", "1")
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer devnull.Close()
	for _, bad := range []string{"banana", "fd7a:115c:a1e0::/48", "192.0.2.0/24,"} {
		dir := t.TempDir()
		db := filepath.Join(dir, "never.sqlite")
		if rc := run([]string{"--db", db, "--listen", "127.0.0.1:0", "--metrics-allow-cidrs", bad}, devnull, devnull); rc != 64 {
			t.Errorf("flag %q: rc=%d want 64", bad, rc)
		}
		t.Setenv("FCP_METRICS_ALLOW_CIDRS", bad)
		if rc := run([]string{"--db", db, "--listen", "127.0.0.1:0"}, devnull, devnull); rc != 64 {
			t.Errorf("env %q: rc=%d want 64", bad, rc)
		}
		t.Setenv("FCP_METRICS_ALLOW_CIDRS", "")
		if _, err := os.Stat(db); err == nil {
			t.Errorf("%q: store was opened", bad)
		}
	}
}

// Queued admission only runs if the tick hands it a pass: installed is not
// adopted, so the ticker's OnTick must call Server.QueueTick.
func TestTickRunsQueuePass(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(src), "tk := &tick.Ticker{")
	j := strings.Index(string(src), "go tk.Run(")
	if i < 0 || j < i || !strings.Contains(string(src)[i:j], "srv.QueueTick(ctx)") {
		t.Fatal("the tick.Ticker OnTick does not call srv.QueueTick(ctx)")
	}
}

// ---- restore drill ----

func TestLoopbackListen(t *testing.T) {
	good := []string{"127.0.0.1:8080", "127.0.0.1:0", "[::1]:9", "127.0.0.2:80"}
	for _, a := range good {
		if err := loopbackListen(a); err != nil {
			t.Errorf("%q refused: %v", a, err)
		}
	}
	bad := []string{
		"", ":8080", "0.0.0.0:8080", "[::]:8080", "192.0.2.10:8080", "198.51.100.1:1", "localhost:8080",
		"127.0.0.1", "127.0.0.1:abc", "127.0.0.1:70000", "127.0.0.1:-1", "example.com:80",
	}
	for _, a := range bad {
		if err := loopbackListen(a); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
}

// A drill pointed at a non-loopback listener exits 64 before it opens the store.
func TestRestoreDrillRefusesNonLoopback(t *testing.T) {
	t.Setenv("FCP_MULTIHOST", "1")
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer devnull.Close()
	for _, addr := range []string{":8080", "0.0.0.0:8080", "192.0.2.10:8080", "localhost:8080", "[::]:8080"} {
		db := filepath.Join(t.TempDir(), "never.sqlite")
		if rc := run([]string{"--restore-drill", "--listen", addr, "--db", db}, devnull, devnull); rc != 64 {
			t.Errorf("--listen %s: rc=%d want 64", addr, rc)
		}
		if _, err := os.Stat(db); err == nil {
			t.Errorf("--listen %s: store was opened", addr)
		}
	}
}

func TestReadOnlyFilter(t *testing.T) {
	var called []string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = append(called, r.Method)
		w.WriteHeader(200)
	})
	h := readOnly(inner)
	for _, m := range []string{"GET", "HEAD"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(m, "/v1/fleet", nil))
		if rec.Code != 200 {
			t.Errorf("%s: %d want 200", m, rec.Code)
		}
	}
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH", "OPTIONS"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(m, "/v1/run", strings.NewReader("{}")))
		if rec.Code != 405 {
			t.Errorf("%s: %d want 405", m, rec.Code)
		}
		if got := strings.TrimSpace(rec.Body.String()); got != `{"error":"restore drill: read-only"}` {
			t.Errorf("%s: body %q", m, got)
		}
		if rec.Header().Get("Allow") != "GET, HEAD" || !strings.Contains(rec.Header().Get("Content-Type"), "json") {
			t.Errorf("%s: headers %v", m, rec.Header())
		}
	}
	if len(called) != 2 {
		t.Errorf("inner handler saw %v, want only GET and HEAD", called)
	}
}

// A drill builds none of the background parts; a normal run builds all of them.
func TestComponentsFor(t *testing.T) {
	if c := componentsFor(true); c != (components{}) {
		t.Errorf("drill components %+v, want none", c)
	}
	n := componentsFor(false)
	all := components{true, true, true, true, true, true, true, true, true}
	if n != all {
		t.Errorf("normal components %+v, want all", n)
	}
}

// serveDrill is the whole drill path: it must not name the ticker, launcher,
// notifiers, relay poller, evidence log or a placer, and it must filter methods
// and log the mode line.
func TestServeDrillBuildsNoBackgroundParts(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	i := strings.Index(s, "func serveDrill(")
	j := strings.Index(s, "// httpPost adapts")
	if i < 0 || j < i {
		t.Fatal("serveDrill not found")
	}
	body := s[i:j]
	for _, bad := range []string{"tick.", "launch.", "notify.", "drain.", "relayrev.", "evidence.", "place.", "Launcher:", "Placer:", "Evidence:", "OnJobExit", "QueueTick", "Relay:"} {
		if strings.Contains(body, bad) {
			t.Errorf("serveDrill mentions %q", bad)
		}
	}
	for _, want := range []string{"readOnly(srv.Handler())", "restore drill mode: read-only, no ticker, no launcher"} {
		if !strings.Contains(body, want) {
			t.Errorf("serveDrill lacks %q", want)
		}
	}
	// the normal path hands the drill off before it builds any of them
	k := strings.Index(s, "return serveDrill(ctx")
	for _, built := range []string{"tk := &tick.Ticker{", "&launch.SSH{", "cn := &notify.Completion{", "dn := &drain.Notifier{", "relayPoll := &relayrev.Poller{"} {
		at := strings.Index(s, built)
		if k < 0 || at < 0 || at < k {
			t.Errorf("%q is built before the drill hand-off (or missing)", built)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// The real run in drill mode on a copy holding one host: migrations run, the
// registry is not read (the path below does not exist), GET answers, POST does
// not, nothing writes a host row, and the one mode line is logged.
func TestRestoreDrillServesReadOnly(t *testing.T) {
	t.Setenv("FCP_MULTIHOST", "1")
	dir := t.TempDir()
	db := filepath.Join(dir, "copy.sqlite")
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureHost(context.Background(), model.RegistryHost{Hid: "node-9", RegistryName: "node-9", Platform: "linux", Scope: "personal", OwnerClass: "personal"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	st.Close()
	logf := filepath.Join(dir, "log")
	lf, err := os.Create(logf)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runCtx(ctx, []string{
			"--restore-drill", "--listen", fmt.Sprintf("127.0.0.1:%d", port), "--db", db,
			"--registry", filepath.Join(dir, "no-such-registry.yaml"), "--evidence", dir, "--receipts", dir,
		}, lf, lf)
	}()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	get := func(path string) (int, []byte) {
		resp, err := http.Get(base + path)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if code, _ := get("/v1/healthz"); code == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("drill controller never answered /v1/healthz")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, p := range []string{"/v1/fleet", "/v1/hosts"} {
		code, b := get(p)
		var doc map[string]any
		if code != 200 || json.Unmarshal(b, &doc) != nil {
			t.Fatalf("GET %s: %d %.200s", p, code, b)
		}
		hs, _ := doc["hosts"].([]any)
		if len(hs) != 1 {
			t.Errorf("GET %s: %d hosts, want the copy's 1", p, len(hs))
		}
	}
	resp, err := http.Post(base+"/v1/run", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	pb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 405 || !strings.Contains(string(pb), "restore drill: read-only") {
		t.Errorf("POST /v1/run: %d %s", resp.StatusCode, pb)
	}
	cancel()
	select {
	case rc := <-done:
		if rc != 0 {
			t.Errorf("rc=%d want 0", rc)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("drill controller did not stop")
	}
	lb, _ := os.ReadFile(logf)
	if !strings.Contains(string(lb), "restore drill mode: read-only, no ticker, no launcher") {
		t.Errorf("log lacks the mode line:\n%s", lb)
	}
	for _, bad := range []string{"registry:", "relay: polling", "lease expired", "drain:"} {
		if strings.Contains(string(lb), bad) {
			t.Errorf("log shows normal-mode activity %q:\n%s", bad, lb)
		}
	}
}

func TestRunBadCFAccessConfig(t *testing.T) {
	t.Setenv("FCP_MULTIHOST", "1")
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer devnull.Close()
	db := filepath.Join(t.TempDir(), "never.sqlite")
	if rc := run([]string{"--db", db, "--listen", "127.0.0.1:0", "--cf-access-aud", "aud-1"}, devnull, devnull); rc != 64 {
		t.Fatalf("AUD without team/jwks: rc=%d want 64", rc)
	}
	if rc := run([]string{"--db", db, "--listen", "127.0.0.1:0", "--cf-access-team-domain", "team.cloudflareaccess.com"}, devnull, devnull); rc != 64 {
		t.Fatalf("team without AUD: rc=%d want 64", rc)
	}
	if _, err := os.Stat(db); err == nil {
		t.Fatal("store opened on bad CF Access config")
	}
}

func TestServeDrillSupportsH2C(t *testing.T) {
	t.Setenv("FCP_MULTIHOST", "1")
	dir := t.TempDir()
	db := filepath.Join(dir, "drill.sqlite")
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer devnull.Close()
	done := make(chan int, 1)
	go func() {
		done <- runCtx(ctx, []string{"--restore-drill", "--listen", addr, "--db", db, "--dev-whois", "node-2"}, devnull, devnull)
	}()

	base := "http://" + addr
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	hc := &http.Client{Transport: &http.Transport{Protocols: p}}
	defer hc.CloseIdleConnections()
	gc := fleetv1connect.NewFleetServiceClient(hc, base, connect.WithGRPC())

	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := hc.Get(base + "/v1/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && resp.ProtoMajor == 2 {
				break
			}
			t.Fatalf("GET /v1/healthz over h2c: status=%d proto=%s", resp.StatusCode, resp.Proto)
		}
		if time.Now().After(deadline) {
			t.Fatalf("h2c GET /v1/healthz never succeeded: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// gRPC POST over h2c reaches readOnly and receives 405 Method Not Allowed.
	if _, err := gc.Healthz(context.Background(), connect.NewRequest(&fleetv1.HealthzRequest{})); err == nil || !strings.Contains(err.Error(), "405") {
		t.Fatalf("drill gRPC POST expected 405 from readOnly, got: %v", err)
	}
	cancel()
	if rc := <-done; rc != 0 {
		t.Fatalf("rc=%d want 0", rc)
	}
}
