package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/drain"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/place"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/store"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// Drain proof, hermetic half. The live proof (deploy/fleet-controller/
// drain-proof.sh) needs a host that passed fleet-host-verify; this test walks
// the same sequence through the real HTTP handler, the real SQLite store, the
// real placement engine and the real drain notifier, with only the launcher
// and the fleet-mesh relay faked. Pieces already proven elsewhere are not
// repeated: the notifier's one-post-per-session rule over a fake store
// (drain.TestOneMessagePerSessionPerTransition, TestNoResendOnSecondCheck),
// quiet drain over a fake store (drain.TestQuietDrain*, api.TestDrainNotifyField),
// the 409 and 403 matrix of the endpoints (TestDrainEndpoint, TestUndrainEndpoint)
// and lease-expiry versus completion (TestHeartbeatKeepsLiveScopeAndSettlesAfterLeaseExpiry).

// realPlacer is the controller's wiring (cmd/fleet-controller): the real
// engine, with a receipt that reads PASS for every host.
type realPlacer struct{}

func (realPlacer) Decide(snaps []model.HostSnapshot, req model.Request, now time.Time) model.Decision {
	return place.Decide(snaps, req, now, func(hid string) place.Receipt {
		return place.Receipt{Host: hid, Verdict: "PASS", OK: true, VerifiedAt: now}
	})
}

// relayFake stands in for the fleet-mesh relay on a host: it records every
// POST /v1/inbox/<session> and answers QUEUED.
type relayFake struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits []string
}

func newRelayFake(t *testing.T) *relayFake {
	t.Helper()
	f := &relayFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.hits = append(f.hits, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"verdict":"QUEUED","reason":"queued for the session"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *relayFake) posts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.hits...)
}

func (f *relayFake) hostPort(t *testing.T) (string, int) {
	t.Helper()
	h, p, err := net.SplitHostPort(strings.TrimPrefix(f.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return h, n
}

func postHTTP(ctx context.Context, url string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, nil
}

type drainProof struct {
	t        *testing.T
	r        *rig
	st       *store.Store
	launcher *fakeLauncher
	relay    *relayFake
	notifier *drain.Notifier
	sessions []string
	pid      string // the RUNNING placement
}

// newDrainProof builds the verified, active, tagged host node-2 with n relay
// sessions and one RUNNING job placement.
func newDrainProof(t *testing.T, n int) *drainProof {
	t.Helper()
	ctx := context.Background()
	l := &fakeLauncher{res: agent.LaunchResult{State: "started", StartedAt: t0}}
	r, st := realStoreRig(t, l)
	r.srv.Placer = realPlacer{}
	relay := newRelayFake(t)
	addr, port := relay.hostPort(t)

	// Publish the relay address and the labels the way a probe report does
	// (PUT /v1/hosts clears a self-reported address, so the store call is used).
	ob := func(axis, v string) probe.Label { return probe.Label{Axis: axis, Value: v, State: probe.StateObserved} }
	rep := agent.HostReport{
		Schema: agent.SchemaHost, Hid: "node-2", Tag: model.TagAgentHost,
		Report: probe.Report{
			Schema: probe.Schema, Host: "node-2", ObservedAt: t0, Seats: probe.Seats{Count: 2},
			Labels: []probe.Label{ob("cpu", "std"), ob("mem", "l"), ob("gpu", "none"), ob("host", "alwayson"), ob("net", "direct"), ob("st", "local,home")},
			Facts:  map[string]string{"magicdns": addr, "tailnet_ip": addr},
		},
	}
	if err := st.ApplyHostReport(ctx, rep, t0); err != nil {
		t.Fatal(err)
	}
	d := &drainProof{t: t, r: r, st: st, launcher: l, relay: relay}
	d.notifier = &drain.Notifier{
		Store: st, Post: postHTTP, RelayPort: port, FromHost: "studio-host",
		Now: func() time.Time { return t0 }, Sleep: func(context.Context, time.Duration) {},
	}
	d.beat(nil)

	body := model.SessionsBody{Schema: model.SchemaSessions, Host: "node-2", ObservedAt: t0}
	for i := 0; i < n; i++ {
		id := "sess-" + strconv.Itoa(i)
		d.sessions = append(d.sessions, id)
		body.Sessions = append(body.Sessions, model.Session{SessionID: id, Tool: "claude", Inbox: "uds", SeenAt: t0})
	}
	if w := r.do("PUT", "/v1/hosts/node-2/sessions", addrNode2, body); w.Code != 204 && w.Code != 200 {
		t.Fatalf("sessions: %d %s", w.Code, w.Body.String())
	}

	w := r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) {
		m["kind"] = "job"
		m["cmd"] = []string{"sleep", "600"}
	}))
	if w.Code != 201 {
		t.Fatalf("run: %d %s", w.Code, w.Body.String())
	}
	ps, err := st.Placements(ctx, nil, 10)
	if err != nil || len(ps) != 1 || ps[0].State != model.PlRunning || ps[0].Hid != "node-2" {
		t.Fatalf("want one RUNNING placement on node-2: %+v %v", ps, err)
	}
	d.pid = ps[0].PlacementID
	return d
}

// beat sends a heartbeat carrying the job's scope unless omitted (nil units
// with live=false is an authoritative inventory in which the scope is gone).
func (d *drainProof) beat(units []agent.UnitState) {
	d.t.Helper()
	hb := agent.Heartbeat{Schema: agent.SchemaHeartbeat, Hid: "node-2", Units: units, NProc: 8}
	if w := d.r.do("POST", "/v1/hosts/node-2/heartbeat", addrNode2, hb); w.Code != 200 {
		d.t.Fatalf("heartbeat: %d %s", w.Code, w.Body.String())
	}
}

func (d *drainProof) liveUnit() []agent.UnitState {
	spec := agent.LaunchSpec{Kind: "job", PlacementID: d.pid}
	return []agent.UnitState{{Unit: spec.Unit(), Kind: "job", PlacementID: d.pid, Active: true}}
}

func (d *drainProof) state(pid string) string {
	d.t.Helper()
	p, err := d.st.Placement(context.Background(), pid)
	if err != nil {
		d.t.Fatal(err)
	}
	return p.State
}

func (d *drainProof) hostState() model.Host {
	d.t.Helper()
	h, err := d.st.Host(context.Background(), "node-2")
	if err != nil {
		d.t.Fatal(err)
	}
	return h
}

func (d *drainProof) check() {
	d.t.Helper()
	if err := d.notifier.Check(context.Background()); err != nil {
		d.t.Fatalf("notifier: %v", err)
	}
}

func TestDrainProofHermetic(t *testing.T) {
	ctx := context.Background()
	const nSessions = 3

	t.Run("notify default: running job survives, one post per session, no new placement, completion writes one ledger row, undrain is verified-only", func(t *testing.T) {
		d := newDrainProof(t, nSessions)

		// Control for (a): before the drain the real engine picks node-2 for the same request.
		snaps, err := d.st.Snapshots(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pre := realPlacer{}.Decide(snaps, model.Request{Kind: "job", Classes: map[string]string{"mem": "l"}, PreferHid: "node-2"}, t0)
		if pre.Chosen != "node-2" {
			t.Fatalf("control: active verified host must be eligible before the drain: %+v", pre)
		}
		before := len(d.launcher.specs)

		if w := d.r.do("POST", "/v1/hosts/node-2/drain", addrNode1, map[string]any{"reason": "drain proof"}); w.Code != 200 {
			t.Fatalf("drain: %d %s", w.Code, w.Body.String())
		}
		if h := d.hostState(); h.State != model.HostDraining {
			t.Fatalf("host state %s", h.State)
		}

		// (c) every session gets exactly one post; a second check adds none.
		d.check()
		d.check()
		posts := d.relay.posts()
		if len(posts) != nSessions {
			t.Fatalf("posts %v, want %d", posts, nSessions)
		}
		seen := map[string]int{}
		for _, p := range posts {
			seen[p]++
		}
		for _, id := range d.sessions {
			if seen["POST /v1/inbox/"+id] != 1 {
				t.Errorf("session %s posted %d times: %v", id, seen["POST /v1/inbox/"+id], posts)
			}
		}

		// (a) no new placement lands on the draining host.
		d.r.srv.Rand = bytes.NewReader(bytes.Repeat([]byte{0x6d}, 4096))
		w := d.r.do("POST", "/v1/run", addrNode1, runReq(func(m map[string]any) { m["kind"] = "job"; m["prefer_hid"] = "node-2" }))
		if w.Code != 409 {
			t.Fatalf("run on a draining host: %d %s", w.Code, w.Body.String())
		}
		var pb struct {
			PlacementID string
			State, Hid  string
			Decision    model.Decision
		}
		_ = json.Unmarshal(w.Body.Bytes(), &pb)
		if pb.Hid != "" || pb.State != model.PlFailed || pb.Decision.Chosen != "" {
			t.Fatalf("refused placement: %+v", pb)
		}
		if len(pb.Decision.Candidates) != 1 || pb.Decision.Candidates[0].Eligible || pb.Decision.Candidates[0].Cause != "state" ||
			!strings.Contains(strings.Join(pb.Decision.Candidates[0].Reasons, ";"), "state draining") {
			t.Fatalf("candidate must be rejected for state draining: %+v", pb.Decision.Candidates)
		}
		if len(d.launcher.specs) != before {
			t.Fatalf("a launch reached the drained host: %d -> %d", before, len(d.launcher.specs))
		}

		// (b) the drain never ends the running placement; a heartbeat that still
		// lists its scope keeps it RUNNING and keeps the host draining.
		d.beat(d.liveUnit())
		if s := d.state(d.pid); s != model.PlRunning {
			t.Fatalf("running placement is %s after the drain", s)
		}
		if len(d.launcher.stopped) != 0 {
			t.Fatalf("drain stopped scopes: %v", d.launcher.stopped)
		}
		if h := d.hostState(); h.State != model.HostDraining {
			t.Fatalf("heartbeat changed a draining host to %s", h.State)
		}
		if rows, _ := d.st.Ledger(ctx, 50); ledgerCount(rows, d.pid) != 0 {
			t.Fatalf("a running placement has a ledger row")
		}

		// (d) the scope disappears from the authoritative inventory: the
		// placement completes and writes exactly one ledger row, however many
		// later heartbeats arrive. The clock moves past the young-absence grace
		// first: absence right after a launch is not trusted.
		d.r.srv.Now = func() time.Time { return t0.Add(youngAbsenceGrace) }
		d.beat(nil)
		d.beat(nil)
		if s := d.state(d.pid); s != model.PlExited {
			t.Fatalf("placement after the scope vanished: %s", s)
		}
		rows, err := d.st.Ledger(ctx, 50)
		if err != nil || ledgerCount(rows, d.pid) != 1 {
			t.Fatalf("ledger rows for %s: %d (%v)", d.pid, ledgerCount(rows, d.pid), err)
		}
		if h := d.hostState(); h.State != model.HostDraining {
			t.Fatalf("completion changed the host to %s", h.State)
		}

		// (e) undrain: refused while the host carries no verification record,
		// accepted once it does.
		v := t0
		if err := d.st.SetVerification(ctx, "node-2", nil, "", t0); err != nil {
			t.Fatal(err)
		}
		if w := d.r.do("POST", "/v1/hosts/node-2/undrain", addrNode1, nil); w.Code != 409 || !strings.Contains(w.Body.String(), "no verified receipt") {
			t.Fatalf("undrain of an unverified host: %d %s", w.Code, w.Body.String())
		}
		if h := d.hostState(); h.State != model.HostDraining {
			t.Fatalf("refused undrain changed the host to %s", h.State)
		}
		if err := d.st.SetVerification(ctx, "node-2", &v, "digest-a", t0); err != nil {
			t.Fatal(err)
		}
		if w := d.r.do("POST", "/v1/hosts/node-2/undrain", addrNode1, nil); w.Code != 200 {
			t.Fatalf("undrain of a verified host: %d %s", w.Code, w.Body.String())
		}
		if h := d.hostState(); h.State != model.HostActive {
			t.Fatalf("host after undrain: %s", h.State)
		}
	})

	t.Run("notify false: the host drains and nobody is messaged", func(t *testing.T) {
		d := newDrainProof(t, nSessions)
		w := d.r.do("POST", "/v1/hosts/node-2/drain", addrNode1, map[string]any{"reason": "quiet proof", "notify": false})
		if w.Code != 200 {
			t.Fatalf("drain: %d %s", w.Code, w.Body.String())
		}
		d.check()
		d.check()
		if posts := d.relay.posts(); len(posts) != 0 {
			t.Fatalf("a quiet drain messaged sessions: %v", posts)
		}
		if s := d.state(d.pid); s != model.PlRunning {
			t.Fatalf("running placement is %s", s)
		}
	})
}

func ledgerCount(rows []model.LedgerRow, pid string) int {
	n := 0
	for _, r := range rows {
		if r.PlacementID == pid {
			n++
		}
	}
	return n
}
