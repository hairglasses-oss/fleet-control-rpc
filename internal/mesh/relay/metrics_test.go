package relay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/discover"
)

func scrape(t *testing.T, f *fix) string {
	t.Helper()
	resp, err := http.Get(f.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("status %d content-type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func wantLine(t *testing.T, body, line string) {
	t.Helper()
	for _, l := range strings.Split(body, "\n") {
		if l == line {
			return
		}
	}
	t.Fatalf("metrics lack %q in:\n%s", line, body)
}

func TestMetricsCountsVerdictsAuthAndInbound(t *testing.T) {
	f := newFix(t, nil, nil)
	before := scrape(t, f)
	// Every series of a closed set exists before anything happened.
	wantLine(t, before, `fleet_mesh_messages_total{verdict="QUEUED"} 0`)
	wantLine(t, before, `fleet_mesh_messages_total{verdict="REFUSED_BY_RECEIVER"} 0`)
	wantLine(t, before, `fleet_mesh_publish_total{result="http_error"} 0`)
	wantLine(t, before, `fleet_mesh_publish_last_success_timestamp_seconds 0`)
	wantLine(t, before, `fleet_mesh_auth_total{where="inbox",allowed="false"} 0`)

	setInbound(f, "sid-b", discover.InboundRefuse, discover.InboundSourceUser, "r")
	if _, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "o", Body: "one", MsgID: "sid-a"}); code != 202 {
		t.Fatalf("code %d", code)
	}
	if _, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "o", Body: "two", MsgID: "sid-a"}); code != 202 {
		t.Fatalf("code %d", code)
	}
	if _, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "o", Body: "x", MsgID: "nobody"}); code != 404 {
		t.Fatalf("code %d", code)
	}
	if _, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "o", Body: "x", MsgID: "sid-b"}); code != 502 {
		t.Fatalf("code %d", code)
	}
	if _, code := post(t, f.srv.URL, Inbound{FromHost: "node-1", FromSession: "s", FromName: "o", Body: "x", MsgID: "dup"}); code != 409 {
		t.Fatalf("code %d", code)
	}
	after := scrape(t, f)
	wantLine(t, after, `fleet_mesh_messages_total{verdict="QUEUED"} 2`)
	wantLine(t, after, `fleet_mesh_messages_total{verdict="NO_SESSION"} 1`)
	wantLine(t, after, `fleet_mesh_messages_total{verdict="REFUSED_BY_RECEIVER"} 1`)
	wantLine(t, after, `fleet_mesh_messages_total{verdict="AMBIGUOUS"} 1`)
	wantLine(t, after, `fleet_mesh_messages_total{verdict="other"} 0`)
	wantLine(t, after, `fleet_mesh_auth_total{where="inbox",allowed="true"} 5`)
	wantLine(t, after, `fleet_mesh_sessions{tool="claude",inbox="uds"} 3`)
	wantLine(t, after, `fleet_mesh_sessions{tool="claude",inbox="none"} 1`)
	wantLine(t, after, `fleet_mesh_sessions{tool="codex",inbox="tmux"} 0`)
	wantLine(t, after, `fleet_mesh_scan_errors 0`)
	if !regexp.MustCompile(`(?m)^fleet_mesh_build_info\{revision="[^"]+",modified="[^"]+"\} 1$`).MatchString(after) {
		t.Fatalf("no build_info line:\n%s", after)
	}
	// Labels are closed sets: nothing a sender or a session chose appears.
	for _, leak := range []string{"sid-a", "sid-b", "alpha", "nobody", "node-1", "node-2"} {
		if strings.Contains(after, leak) {
			t.Fatalf("metrics carry %q:\n%s", leak, after)
		}
	}
	// Every sample line is `name{labels} integer` or `name integer`.
	sample := regexp.MustCompile(`^[a-z_]+(\{[a-z_]+="[^"]*"(,[a-z_]+="[^"]*")*\})? -?[0-9]+$`)
	for _, l := range strings.Split(strings.TrimSpace(after), "\n") {
		if strings.HasPrefix(l, "# HELP ") || strings.HasPrefix(l, "# TYPE ") {
			continue
		}
		if !sample.MatchString(l) {
			t.Fatalf("not a sample line: %q", l)
		}
	}
}

func TestMetricsInboundGaugeFollowsTheScan(t *testing.T) {
	f := newFix(t, nil, nil)
	ss := sessionsWith("accept", "accept", "hold", "refuse", "unknown")
	f.r.disc = func(context.Context) (discover.Report, []discover.Local) {
		return discover.Report{Schema: discover.Schema, Host: "node-2", Sessions: ss}, nil
	}
	f.r.Rescan(context.Background())
	body := scrape(t, f)
	wantLine(t, body, `fleet_mesh_sessions_inbound{inbound="accept"} 2`)
	wantLine(t, body, `fleet_mesh_sessions_inbound{inbound="hold"} 1`)
	wantLine(t, body, `fleet_mesh_sessions_inbound{inbound="refuse"} 1`)
	wantLine(t, body, `fleet_mesh_sessions_inbound{inbound="unknown"} 1`)
}

func TestMetricsCountPublishOutcomes(t *testing.T) {
	f := newFix(t, nil, nil)
	status := 200
	fcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	f.r.cfg.FCPURL = fcp.URL
	f.r.publish(context.Background(), discover.Report{})
	f.r.publish(context.Background(), discover.Report{})
	status = 403
	f.r.publish(context.Background(), discover.Report{})
	fcp.Close()
	f.r.publish(context.Background(), discover.Report{})
	body := scrape(t, f)
	wantLine(t, body, `fleet_mesh_publish_total{result="ok"} 2`)
	wantLine(t, body, `fleet_mesh_publish_total{result="http_error"} 1`)
	wantLine(t, body, `fleet_mesh_publish_total{result="transport_error"} 1`)
	if strings.Contains(body, "fleet_mesh_publish_last_success_timestamp_seconds 0\n") {
		t.Fatal("last success stayed 0 after an accepted publish")
	}
}

func TestMetricsUnknownVerdictAndWhereAreFolded(t *testing.T) {
	var m relayMetrics
	m.countMessage("SOMETHING_NEW node-1/sid")
	m.countAuth("made-up", true)
	if m.messages["other"] != 1 || len(m.messages) != 1 {
		t.Fatalf("%v", m.messages)
	}
	if m.auth["other|true"] != 1 || len(m.auth) != 1 {
		t.Fatalf("%v", m.auth)
	}
}
