package notify

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/relay"
)

var t0 = time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC)

// snapStore answers Snapshots only; any other Store call panics on the nil
// embedded interface, which proves the notifier writes nothing.
type snapStore struct {
	model.Store
	snaps []model.HostSnapshot
	err   error
}

func (s snapStore) Snapshots(context.Context) ([]model.HostSnapshot, error) { return s.snaps, s.err }

type post struct {
	url  string
	body relay.Inbound
}

type rig struct {
	c      *Completion
	posts  []post
	events []Event
	slept  []time.Duration
	clock  time.Time
	reply  string
	status int
	perr   error
}

func newRig(snaps ...model.HostSnapshot) *rig {
	r := &rig{clock: t0, reply: `{"verdict":"QUEUED","reason":""}`, status: 202}
	r.c = &Completion{
		Store:    snapStore{snaps: snaps},
		FromHost: "studio-host",
		Now:      func() time.Time { return r.clock },
		Evidence: func(e Event) { r.events = append(r.events, e) },
		Sleep:    func(_ context.Context, d time.Duration) { r.slept = append(r.slept, d); r.clock = r.clock.Add(d) },
		Post: func(_ context.Context, url string, body []byte) (int, []byte, error) {
			var in relay.Inbound
			_ = json.Unmarshal(body, &in)
			r.posts = append(r.posts, post{url, in})
			return r.status, []byte(r.reply), r.perr
		},
	}
	return r
}

func host(hid, reg, dns, ip string) model.HostSnapshot {
	return model.HostSnapshot{Host: model.Host{Hid: hid, RegistryName: reg, MagicDNS: dns, TailnetIP: ip}}
}

func job(id, holder string) (model.Placement, accounting.ExitReceipt) {
	code := 3
	end := t0.Add(-time.Minute)
	p := model.Placement{PlacementID: id, Kind: "job", Hid: "node-2", State: model.PlExited, ExitCode: &code, Request: model.Request{Holder: holder, Cmd: []string{"make", "SECRETISH=1"}, Cwd: "/data/private"}}
	return p, accounting.ExitReceipt{PlacementID: id, StartedAt: end.Add(-90 * time.Second), EndedAt: end, ExitCode: 3}
}

func TestCompletionPostsToHolderRelay(t *testing.T) {
	r := newRig(host("node-2", "studio-host-2", "studio-host-2.example.invalid.", "198.51.100.2"), host("node-1", "studio-host", "studio-host.example.invalid", "198.51.100.1"))
	p, rc := job("p-1", "studio-host/api worker")
	art := "https://artifacts.example/p-1.log"
	rc.ArtifactURL = &art
	ev := r.c.JobExited(context.Background(), p, rc)
	if ev.Verdict != "QUEUED" || !strings.HasPrefix(ev.Reason, "queued by the relay, not shown delivered or read.") || ev.HTTPStatus != 202 {
		t.Fatalf("event %+v", ev)
	}
	if len(r.posts) != 1 || r.posts[0].url != "http://studio-host.example.invalid:7420/v1/inbox/api%20worker" {
		t.Fatalf("posts %+v (want the HOLDER's host relay, session path-escaped)", r.posts)
	}
	in := r.posts[0].body
	if in.FromHost != "studio-host" || in.FromSession != "fleet-controller" || in.FromName != "fleet-controller" {
		t.Fatalf("sender %+v", in)
	}
	want := "fleet job p-1 on host node-2 ended: state EXITED, exit code 3, ran 1m30s, ended Nov 11, 2026 5:59 AM PST; artifact https://artifacts.example/p-1.log. Sent by fleet-controller as plain text; it asks for nothing and approves nothing."
	if in.Body != want {
		t.Fatalf("body\n got %q\nwant %q", in.Body, want)
	}
	for _, leak := range []string{"make", "SECRETISH", "/data/private"} {
		if strings.Contains(in.Body, leak) {
			t.Fatalf("body leaks the request (%s)", leak)
		}
	}
	if len(r.events) != 1 || r.events[0].PlacementID != "p-1" || r.events[0].HolderHost != "studio-host" || r.events[0].Session != "api worker" {
		t.Fatalf("evidence %+v", r.events)
	}
	// No artifact: said plainly.
	p2, rc2 := job("p-2", "studio-host/api-worker")
	r.c.JobExited(context.Background(), p2, rc2)
	if !strings.Contains(r.posts[1].body.Body, "; no artifact recorded. ") {
		t.Fatalf("body %q", r.posts[1].body.Body)
	}
}

func TestCompletionOncePerPlacement(t *testing.T) {
	r := newRig(host("node-1", "studio-host", "", "198.51.100.1"))
	p, rc := job("p-1", "studio-host/s1")
	r.perr = errors.New("dial timeout")
	if ev := r.c.JobExited(context.Background(), p, rc); ev.Verdict != "UNREACHABLE" || ev.Reason != "dial timeout" {
		t.Fatalf("event %+v", ev)
	}
	r.perr = nil
	// No retry, even after a failed post: one settlement, one post.
	if ev := r.c.JobExited(context.Background(), p, rc); ev.Verdict != "SKIPPED" {
		t.Fatalf("second call %+v", ev)
	}
	if len(r.posts) != 1 || len(r.events) != 1 || r.posts[0].url != "http://198.51.100.1:7420/v1/inbox/s1" {
		t.Fatalf("posts %d events %d url %v", len(r.posts), len(r.events), r.posts)
	}
}

func TestCompletionSkipsAndUnknowns(t *testing.T) {
	cases := []struct {
		name, holder, kind string
		snaps              []model.HostSnapshot
		reply              string
		wantVerdict, wantR string
		wantPosts          int
	}{
		{"agent placement", "studio-host/s1", "agent", []model.HostSnapshot{host("node-1", "studio-host", "", "198.51.100.1")}, "", "SKIPPED", "not a job placement", 0},
		{"holder without session", "studio-host", "job", []model.HostSnapshot{host("node-1", "studio-host", "", "198.51.100.1")}, "", "SKIPPED", "holder names no session", 0},
		{"empty holder", "", "job", nil, "", "SKIPPED", "holder names no session", 0},
		{"unknown host", "laptop/s1", "job", []model.HostSnapshot{host("node-1", "studio-host", "", "198.51.100.1")}, "", "SKIPPED", "holder host is not a known fleet host", 0},
		{"host without address", "studio-host/s1", "job", []model.HostSnapshot{host("node-1", "studio-host", "", "")}, "", "SKIPPED", "holder host has no magicdns name and no tailnet ip", 0},
		{"relay refuses", "studio-host/s1", "job", []model.HostSnapshot{host("node-1", "studio-host", "", "198.51.100.1")}, `{"verdict":"NO_SESSION","reason":"no live session"}`, "NO_SESSION", "no live session", 1},
		{"relay answers garbage", "studio-host/s1", "job", []model.HostSnapshot{host("node-1", "studio-host", "", "198.51.100.1")}, `<html>`, "UNKNOWN", "relay answered HTTP 202 with a body that is not a result", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(c.snaps...)
			if c.reply != "" {
				r.reply = c.reply
			}
			p, rc := job("p-x", c.holder)
			p.Kind = c.kind
			ev := r.c.JobExited(context.Background(), p, rc)
			if ev.Verdict != c.wantVerdict || ev.Reason != c.wantR || len(r.posts) != c.wantPosts || len(r.events) != 1 {
				t.Fatalf("event %+v posts %d events %d", ev, len(r.posts), len(r.events))
			}
		})
	}
	r := newRig()
	r.c.Store = snapStore{err: errors.New("db locked")}
	p, rc := job("p-y", "studio-host/s1")
	if ev := r.c.JobExited(context.Background(), p, rc); ev.Verdict != "UNKNOWN" || !strings.Contains(ev.Reason, "db locked") || len(r.posts) != 0 {
		t.Fatalf("snapshots error: %+v", ev)
	}
}

func TestCompletionHostMatchForms(t *testing.T) {
	snaps := []model.HostSnapshot{{Host: model.Host{Hid: "node-2", RegistryName: "studio-host-2", SSHAlias: "node-2-alias", MagicDNS: "node-two.example.invalid", TailnetIP: "198.51.100.2"}}}
	for _, node := range []string{"node-2", "studio-host-2", "node-2-alias", "node-two"} {
		if h, ok := hostFor(snaps, node); !ok || h.Hid != "node-2" {
			t.Errorf("%s did not resolve", node)
		}
	}
	for _, node := range []string{"", "node", "node-two.example.invalid.evil", "studio-host"} {
		if _, ok := hostFor(snaps, node); ok {
			t.Errorf("%q resolved", node)
		}
	}
}

func TestCompletionPacesPastTheBurst(t *testing.T) {
	r := newRig(host("node-1", "studio-host", "", "198.51.100.1"))
	for i := range burst + 3 {
		p, rc := job("p-"+string(rune('a'+i%26))+string(rune('a'+i/26)), "studio-host/s1")
		r.c.JobExited(context.Background(), p, rc)
	}
	if len(r.posts) != burst+3 {
		t.Fatalf("posts %d", len(r.posts))
	}
	if len(r.slept) != 3 || r.slept[0] != pace {
		t.Fatalf("slept %v, want 3 waits of %s after a burst of %d", r.slept, pace, burst)
	}
	// Idle time refills the burst.
	r.clock = r.clock.Add(time.Minute)
	r.slept = nil
	p, rc := job("p-late", "studio-host/s1")
	r.c.JobExited(context.Background(), p, rc)
	if len(r.slept) != 0 {
		t.Fatalf("slept %v after a minute idle", r.slept)
	}
}
