package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

type seenReq struct {
	Method, Path, RawPath, CType, Body string
}

// recorder serves a scripted status/body and records every request.
type recorder struct {
	status int
	body   string
	seen   []seenReq
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	r.seen = append(r.seen, seenReq{req.Method, req.URL.Path, req.URL.RawPath, req.Header.Get("Content-Type"), string(b)})
	w.WriteHeader(r.status)
	io.WriteString(w, r.body)
}

func newRecorder(t *testing.T, status int, body string) (*recorder, *Client) {
	t.Helper()
	r := &recorder{status: status, body: body}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return r, &Client{BaseURL: srv.URL}
}

func hostReport(hid string) HostReport {
	return HostReport{Schema: SchemaHost, Hid: hid, Tag: "agent-host", Report: probe.Report{Schema: "x", Host: hid}}
}

func TestPutHost(t *testing.T) {
	good := hostReport("node-2")
	wantBody, _ := json.Marshal(good)
	t.Run("happy", func(t *testing.T) {
		r, c := newRecorder(t, 204, "")
		if err := c.PutHost(context.Background(), good); err != nil {
			t.Fatal(err)
		}
		want := []seenReq{{"PUT", "/v1/hosts/node-2", "", "application/json", string(wantBody)}}
		if len(r.seen) != 1 || r.seen[0] != want[0] {
			t.Fatalf("seen %#v want %#v", r.seen, want)
		}
	})
	t.Run("hid is path escaped", func(t *testing.T) {
		r, c := newRecorder(t, 200, "")
		if err := c.PutHost(context.Background(), hostReport("a b/c")); err != nil {
			t.Fatal(err)
		}
		if r.seen[0].Path != "/v1/hosts/a b/c" || r.seen[0].RawPath != "/v1/hosts/a%20b%2Fc" {
			t.Fatalf("path %q raw %q", r.seen[0].Path, r.seen[0].RawPath)
		}
	})
	refusals := []struct {
		name string
		h    HostReport
		sub  string
	}{
		{"wrong schema", HostReport{Schema: SchemaHeartbeat, Hid: "node-2"}, "schema"},
		{"empty schema", HostReport{Hid: "node-2"}, "schema"},
		{"empty hid", HostReport{Schema: SchemaHost}, "hid"},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			r, c := newRecorder(t, 200, "")
			err := c.PutHost(context.Background(), tc.h)
			if err == nil || !strings.Contains(err.Error(), tc.sub) {
				t.Fatalf("err %v want substring %q", err, tc.sub)
			}
			if len(r.seen) != 0 {
				t.Fatalf("request sent despite refusal: %#v", r.seen)
			}
		})
	}
	t.Run("non-2xx names status and truncates body", func(t *testing.T) {
		long := strings.Repeat("e", 300)
		_, c := newRecorder(t, 403, long)
		err := c.PutHost(context.Background(), good)
		if err == nil {
			t.Fatal("want error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "status 403") || !strings.Contains(msg, strings.Repeat("e", 200)) || strings.Contains(msg, strings.Repeat("e", 201)) {
			t.Fatalf("msg %q", msg)
		}
	})
	t.Run("3xx outside 2xx is error", func(t *testing.T) {
		_, c := newRecorder(t, 300, "x")
		if err := c.PutHost(context.Background(), good); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("transport error", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		c := &Client{BaseURL: url}
		if err := c.PutHost(context.Background(), good); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		r, c := newRecorder(t, 200, "")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := c.PutHost(ctx, good); err == nil {
			t.Fatal("want error")
		}
		if len(r.seen) != 0 {
			t.Fatalf("sent: %#v", r.seen)
		}
	})
}

func TestHeartbeat(t *testing.T) {
	at := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	good := Heartbeat{Schema: SchemaHeartbeat, Hid: "node-1", At: at, Units: []UnitState{}, NProc: 8, Load1: 0.5}
	wantBody, _ := json.Marshal(good)
	t.Run("happy", func(t *testing.T) {
		r, c := newRecorder(t, 200, "{}")
		if err := c.Heartbeat(context.Background(), good); err != nil {
			t.Fatal(err)
		}
		want := seenReq{"POST", "/v1/hosts/node-1/heartbeat", "", "application/json", string(wantBody)}
		if len(r.seen) != 1 || r.seen[0] != want {
			t.Fatalf("seen %#v want %#v", r.seen, want)
		}
	})
	for _, tc := range []struct {
		name string
		hb   Heartbeat
		sub  string
	}{
		{"wrong schema", Heartbeat{Schema: SchemaHost, Hid: "node-1"}, "schema"},
		{"empty hid", Heartbeat{Schema: SchemaHeartbeat}, "hid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, c := newRecorder(t, 200, "")
			err := c.Heartbeat(context.Background(), tc.hb)
			if err == nil || !strings.Contains(err.Error(), tc.sub) {
				t.Fatalf("err %v want %q", err, tc.sub)
			}
			if len(r.seen) != 0 {
				t.Fatalf("sent: %#v", r.seen)
			}
		})
	}
	t.Run("500", func(t *testing.T) {
		_, c := newRecorder(t, 500, "boom")
		err := c.Heartbeat(context.Background(), good)
		if err == nil || !strings.Contains(err.Error(), "status 500") || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("err %v", err)
		}
	})
}

func TestGetServices(t *testing.T) {
	const ok = `{"schema":"fleet.services.v1","generated_at":"2026-11-08T01:30:00Z","services":{"otel":{"grpc":"x:4317"}}}`
	const unavail = `{"schema":"fleet.services.v1","generated_at":null,"services":null}`
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantErr    bool
		wantSchema string
		wantGen    bool
	}{
		{"200", 200, ok, 200, false, SchemaServices, true},
		{"200 wrong schema", 200, `{"schema":"nope","generated_at":"2026-11-08T01:30:00Z"}`, 200, true, "", false},
		{"200 bad json", 200, `{`, 200, true, "", false},
		{"503 body", 503, unavail, 503, false, SchemaServices, false},
		{"503 garbage body", 503, `<html>`, 503, false, "", false},
		{"404", 404, "", 404, true, "", false},
		{"500", 500, unavail, 500, true, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, c := newRecorder(t, tc.status, tc.body)
			svc, st, err := c.GetServices(context.Background())
			if (err != nil) != tc.wantErr || st != tc.wantStatus {
				t.Fatalf("err %v status %d", err, st)
			}
			if svc.Schema != tc.wantSchema || (svc.GeneratedAt != nil) != tc.wantGen {
				t.Fatalf("svc %#v", svc)
			}
			want := seenReq{"GET", "/v1/services", "", "", ""}
			if len(r.seen) != 1 || r.seen[0] != want {
				t.Fatalf("seen %#v", r.seen)
			}
		})
	}
	t.Run("transport error", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		svc, st, err := (&Client{BaseURL: url}).GetServices(context.Background())
		if err == nil || st != 0 || svc.Schema != "" {
			t.Fatalf("svc %#v st %d err %v", svc, st, err)
		}
	})
	t.Run("nil HTTP default", func(t *testing.T) {
		c := &Client{}
		if got := c.httpClient().Timeout; got != 10*time.Second {
			t.Fatalf("timeout %v", got)
		}
	})
}

// stepClock returns t0, t0+1m, t0+2m ... on each call.
func stepClock() func() time.Time {
	t0 := time.Date(2026, 11, 8, 2, 0, 0, 0, time.UTC)
	n := 0
	return func() time.Time {
		n++
		return t0.Add(time.Duration(n-1) * time.Minute)
	}
}

func goodSvc(t *testing.T) Services {
	t.Helper()
	g := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	return Services{Schema: SchemaServices, GeneratedAt: &g, Services: map[string]any{"otel": map[string]any{"grpc": "x:4317"}}}
}

func readState(t *testing.T, path string) MirrorState {
	t.Helper()
	b, err := os.ReadFile(path + ".state")
	if err != nil {
		t.Fatal(err)
	}
	var st MirrorState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestMirrorApply200WritesAndClearsStale(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.json")
	clock := stepClock()
	m := &Mirror{Path: path, Now: clock}
	// first a 503 with no copy: stale set at t0
	st, err := m.Apply(Services{}, 503, nil)
	if err != nil || st.ServicesStaleFrom == nil {
		t.Fatalf("st %#v err %v", st, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Path must not exist after 503 with no prior copy: %v", err)
	}
	// now a good 200 at t0+1m
	svc := goodSvc(t)
	st, err = m.Apply(svc, 200, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantAt := time.Date(2026, 11, 8, 2, 1, 0, 0, time.UTC)
	if st.LastGoodAt == nil || !st.LastGoodAt.Equal(wantAt) || st.ServicesStaleFrom != nil || st.LastStatus != 200 || st.LastError != "" {
		t.Fatalf("st %#v", st)
	}
	wantBody, _ := json.MarshalIndent(svc, "", "  ")
	got, _ := os.ReadFile(path)
	if strings.TrimSpace(string(got)) != string(wantBody) {
		t.Fatalf("body %q want %q", got, wantBody)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", fi.Mode())
	}
	disk := readState(t, path)
	if disk.LastStatus != 200 || disk.ServicesStaleFrom != nil || disk.LastGoodAt == nil || !disk.LastGoodAt.Equal(wantAt) {
		t.Fatalf("disk state %#v", disk)
	}
	// no temp litter
	ents, _ := os.ReadDir(filepath.Dir(path))
	if len(ents) != 2 {
		t.Fatalf("dir has %d entries", len(ents))
	}
}

func TestMirrorApply503KeepsFileAndFirstStaleInstant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.json")
	m := &Mirror{Path: path, Now: stepClock()}
	if _, err := m.Apply(goodSvc(t), 200, nil); err != nil { // t0
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	st1, err := m.Apply(Services{Schema: SchemaServices}, 503, nil) // t0+1m
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 11, 8, 2, 1, 0, 0, time.UTC)
	if st1.ServicesStaleFrom == nil || !st1.ServicesStaleFrom.Equal(t1) || st1.LastStatus != 503 || st1.LastError == "" {
		t.Fatalf("st1 %#v", st1)
	}
	if st1.LastGoodAt == nil || !st1.LastGoodAt.Equal(time.Date(2026, 11, 8, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("last good lost: %#v", st1)
	}
	st2, err := m.Apply(Services{}, 0, errors.New("dial refused")) // t0+2m
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ServicesStaleFrom.Equal(t1) || st2.LastStatus != 0 || st2.LastError != "dial refused" {
		t.Fatalf("st2 %#v", st2)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatalf("file changed on stale path: %q -> %q", before, after)
	}
	disk := readState(t, path)
	if disk.ServicesStaleFrom == nil || !disk.ServicesStaleFrom.Equal(t1) || disk.LastError != "dial refused" {
		t.Fatalf("disk %#v", disk)
	}
}

func TestMirrorApplyNotApplied(t *testing.T) {
	g := time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	tests := []struct {
		name   string
		svc    Services
		status int
		err    error
		sub    string
	}{
		{"wrong schema on 200", Services{Schema: "fleet.services.v0", GeneratedAt: &g}, 200, nil, "schema"},
		{"nil generated_at on 200", Services{Schema: SchemaServices}, 200, nil, "generated_at"},
		{"other status", Services{Schema: SchemaServices, GeneratedAt: &g}, 500, nil, "status 500"},
		{"fetch error beats 200", Services{Schema: SchemaServices, GeneratedAt: &g}, 200, errors.New("read failed"), "read failed"},
		{"503", Services{}, 503, nil, "status 503"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.json")
			m := &Mirror{Path: path, Now: stepClock()}
			st, err := m.Apply(tc.svc, tc.status, tc.err)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("Path written: %v", err)
			}
			if st.LastGoodAt != nil || st.ServicesStaleFrom == nil || st.LastStatus != tc.status || !strings.Contains(st.LastError, tc.sub) {
				t.Fatalf("st %#v", st)
			}
		})
	}
}

func TestMirrorApplyStateAndDirEdgeCases(t *testing.T) {
	t.Run("unparsable state starts fresh", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "services.json")
		os.WriteFile(path+".state", []byte("not json"), 0o644)
		m := &Mirror{Path: path, Now: stepClock()}
		st, err := m.Apply(Services{}, 503, nil)
		if err != nil || st.ServicesStaleFrom == nil {
			t.Fatalf("st %#v err %v", st, err)
		}
		if readState(t, path).LastStatus != 503 {
			t.Fatal("state not rewritten")
		}
	})
	t.Run("missing parent dir is an error and creates nothing", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "run", "fleet")
		m := &Mirror{Path: filepath.Join(parent, "services.json"), Now: stepClock()}
		if _, err := m.Apply(goodSvc(t), 200, nil); err == nil {
			t.Fatal("want error for 200")
		}
		if _, err := m.Apply(Services{}, 503, nil); err == nil {
			t.Fatal("want error for 503 state write")
		}
		if _, err := os.Stat(parent); !os.IsNotExist(err) {
			t.Fatalf("parent created: %v", err)
		}
	})
	t.Run("empty path", func(t *testing.T) {
		if _, err := (&Mirror{}).Apply(Services{}, 503, nil); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("nil Now uses wall clock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "services.json")
		before := time.Now().Add(-time.Second)
		st, err := (&Mirror{Path: path}).Apply(Services{}, 503, nil)
		if err != nil || st.ServicesStaleFrom.Before(before) {
			t.Fatalf("st %#v err %v", st, err)
		}
	})
}

func TestMirrorEndToEndWithClient(t *testing.T) {
	const ok = `{"schema":"fleet.services.v1","generated_at":"2026-11-08T01:30:00Z","services":{"garage":{"endpoints":["a:3900"]}}}`
	r, c := newRecorder(t, 200, ok)
	path := filepath.Join(t.TempDir(), "services.json")
	m := &Mirror{Path: path, Now: stepClock()}
	svc, status, err := c.GetServices(context.Background())
	if _, err := m.Apply(svc, status, err); err != nil {
		t.Fatal(err)
	}
	r.status, r.body = 503, `{"schema":"fleet.services.v1","generated_at":null,"services":null}`
	good, _ := os.ReadFile(path)
	svc, status, err = c.GetServices(context.Background())
	st, aerr := m.Apply(svc, status, err)
	if aerr != nil || st.LastStatus != 503 || st.ServicesStaleFrom == nil {
		t.Fatalf("st %#v err %v", st, aerr)
	}
	after, _ := os.ReadFile(path)
	if string(good) != string(after) || !strings.Contains(string(after), "a:3900") {
		t.Fatalf("file %q", after)
	}
}
