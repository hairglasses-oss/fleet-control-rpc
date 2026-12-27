package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/drain"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

func TestHTTPPost(t *testing.T) {
	var gotBody, gotType, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotType, gotMethod = string(b), r.Header.Get("Content-Type"), r.Method
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"verdict":"NO_SESSION"}`))
	}))
	defer srv.Close()

	post := httpPost(&http.Client{Timeout: 5 * time.Second})
	status, resp, err := post(context.Background(), srv.URL+"/v1/inbox/s1", []byte(`{"body":"x"}`))
	if err != nil || status != 409 || string(resp) != `{"verdict":"NO_SESSION"}` {
		t.Fatalf("status %d resp %q err %v", status, resp, err)
	}
	if gotMethod != "POST" || gotType != "application/json" || gotBody != `{"body":"x"}` {
		t.Errorf("request: %s %q %q", gotMethod, gotType, gotBody)
	}
}

func TestHTTPPostTransportErrors(t *testing.T) {
	post := httpPost(&http.Client{Timeout: 5 * time.Second})
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, _, err := post(context.Background(), url, nil); err == nil {
		t.Error("a closed server is not an error")
	}
	if _, _, err := post(context.Background(), "http://bad host/", nil); err == nil {
		t.Error("a malformed url is not an error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ok := httptest.NewServer(http.NotFoundHandler())
	defer ok.Close()
	if _, _, err := post(ctx, ok.URL, nil); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Errorf("cancelled context: %v", err)
	}
}

func TestHTTPPostCapsTheReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("z", 200<<10)))
	}))
	defer srv.Close()
	_, resp, err := httpPost(&http.Client{Timeout: 5 * time.Second})(context.Background(), srv.URL, nil)
	if err != nil || len(resp) != 64<<10 {
		t.Errorf("reply %d bytes, err %v; want it capped at 64 KiB", len(resp), err)
	}
}

// oneHostStore answers the two reads drain.Notifier makes; any other Store
// method panics on the nil embedded interface.
type oneHostStore struct {
	model.Store
	host     model.Host
	sessions []model.Session
}

func (o oneHostStore) Snapshots(context.Context) ([]model.HostSnapshot, error) {
	return []model.HostSnapshot{{Host: o.host}}, nil
}

func (o oneHostStore) Sessions(context.Context, string, time.Time) ([]model.Session, bool, error) {
	return o.sessions, false, nil
}

// The httpPost comment's claim, end to end: a relay reply longer than the
// 64 KiB cap is cut without an error, and the notifier records UNKNOWN for
// that session (the exchange completed, the answer was unreadable), never
// UNREACHABLE and never the verdict the uncut reply carried.
func TestOversizedRelayReplyIsRecordedUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"verdict":"QUEUED","pad":"` + strings.Repeat("z", 70<<10) + `"}`))
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	since := time.Date(2026, 11, 8, 4, 0, 0, 0, time.UTC)
	var events []drain.Event
	n := &drain.Notifier{
		Store: oneHostStore{
			host:     model.Host{Hid: "node-2", State: model.HostDraining, StateSince: since, StateReason: "test", TailnetIP: host},
			sessions: []model.Session{{SessionID: "s-one"}},
		},
		Post: httpPost(&http.Client{Timeout: 5 * time.Second}), RelayPort: p, FromHost: "studio-host",
		Now:      func() time.Time { return since.Add(time.Minute) },
		Logf:     func(string, ...any) {},
		Evidence: func(e drain.Event) { events = append(events, e) },
	}
	if err := n.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Verdict != drain.VerdictUnknown || events[0].HTTPStatus != 200 {
		t.Fatalf("events %+v, want one UNKNOWN with HTTP 200", events)
	}
}
