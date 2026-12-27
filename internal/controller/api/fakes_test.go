package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var errUnexpected = errors.New("fake: unexpected call")

func (f *fakeStore) RecordUsage(context.Context, string, []agent.FinalUsage) error { return nil }

type releaseCall struct{ ID, Reason string }

type stateCall struct {
	ID, State string
	Launch    *agent.LaunchResult
}

// fakeStore is a map-backed model.Store. Methods a test does not need return
// errUnexpected so a stray call fails loudly.
type fakeStore struct {
	mu sync.Mutex

	hosts    map[string]model.Host
	snaps    []model.HostSnapshot
	sessions map[string][]model.Session
	stale    map[string]bool

	placements map[string]*model.Placement
	order      []string

	renew      model.RenewResult
	renewErr   error
	jobExitErr map[string]error // RecordJobExit result by placement id (absent: errUnexpected)
	acquireErr error
	applyErr   error
	replaceErr error
	releaseErr error

	placementLimits []int      // limit argument of every Placements call
	placementStates [][]string // states argument of every Placements call

	applied  []agent.HostReport
	replaced []model.SessionsBody
	acquires []string // hid/placement/holder/unit
	releases []releaseCall
	states   []stateCall
	renewed  []agent.Heartbeat

	ledger            []model.LedgerRow
	ledgerCalls       int
	ledgerErr         error
	hostStates        []hostStateCall
	hostStateErr      error
	drains            []drainCall
	snapshotFromHosts bool // Snapshot falls back to the hosts map
}

type hostStateCall struct{ Hid, State, Reason string }

type drainCall struct {
	Hid    string
	Notify *bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		hosts:      map[string]model.Host{},
		sessions:   map[string][]model.Session{},
		stale:      map[string]bool{},
		placements: map[string]*model.Placement{},
	}
}

func (f *fakeStore) EnsureHost(context.Context, model.RegistryHost, time.Time) error {
	return errUnexpected
}

func (f *fakeStore) SetVerification(context.Context, string, *time.Time, string, time.Time) error {
	return errUnexpected
}

// SetHostState records the call and applies it to the host map and to the
// matching snapshot, so a following Snapshot read sees the change.
func (f *fakeStore) SetHostState(_ context.Context, hid, state, reason string, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostStateErr != nil {
		return f.hostStateErr
	}
	h, ok := f.hosts[hid]
	if !ok {
		return model.ErrNotFound
	}
	f.hostStates = append(f.hostStates, hostStateCall{hid, state, reason})
	h.State, h.StateReason, h.StateSince = state, reason, now
	f.hosts[hid] = h
	for i := range f.snaps {
		if f.snaps[i].Host.Hid == hid {
			f.snaps[i].Host = h
		}
	}
	return nil
}

// SetHostDrain mirrors the store: an active host becomes draining with the
// quiet flag; a draining host only changes the flag, and only when notify is set.
func (f *fakeStore) SetHostDrain(_ context.Context, hid, reason string, notify *bool, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostStateErr != nil {
		return f.hostStateErr
	}
	h, ok := f.hosts[hid]
	if !ok {
		return model.ErrNotFound
	}
	switch h.State {
	case model.HostDraining:
		if notify == nil {
			return nil
		}
	case model.HostActive:
		h.State, h.StateReason, h.StateSince = model.HostDraining, reason, now
		f.hostStates = append(f.hostStates, hostStateCall{hid, model.HostDraining, reason})
	default:
		return model.ErrBadState
	}
	f.drains = append(f.drains, drainCall{hid, notify})
	h.QuietDrain = notify != nil && !*notify
	f.hosts[hid] = h
	for i := range f.snaps {
		if f.snaps[i].Host.Hid == hid {
			f.snaps[i].Host = h
		}
	}
	return nil
}

func (f *fakeStore) ApplyHostReport(_ context.Context, rep agent.HostReport, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.applyErr != nil {
		return f.applyErr
	}
	f.applied = append(f.applied, rep)
	return nil
}

func (f *fakeStore) Host(_ context.Context, hid string) (model.Host, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hosts[hid]
	if !ok {
		return model.Host{}, model.ErrNotFound
	}
	return h, nil
}

// Snapshot returns the scripted snapshot for hid, else one built from the host
// map; errUnexpected when neither exists.
func (f *fakeStore) Snapshot(_ context.Context, hid string) (model.HostSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sn := range f.snaps {
		if sn.Host.Hid == hid {
			return sn, nil
		}
	}
	if h, ok := f.hosts[hid]; ok && f.snapshotFromHosts {
		return model.HostSnapshot{Host: h}, nil
	}
	return model.HostSnapshot{}, errUnexpected
}

func (f *fakeStore) Snapshots(context.Context) ([]model.HostSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.HostSnapshot(nil), f.snaps...), nil
}

func (f *fakeStore) CreatePlacement(_ context.Context, p model.Placement) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := p
	f.placements[p.PlacementID] = &c
	f.order = append(f.order, p.PlacementID)
	return nil
}

func (f *fakeStore) Acquire(_ context.Context, hid, id, holder, unit string, _ time.Time) (model.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquires = append(f.acquires, hid+"|"+id+"|"+holder+"|"+unit)
	if f.acquireErr != nil {
		return model.Lease{}, f.acquireErr
	}
	pl := f.placements[id]
	slot := 2
	pl.State, pl.Hid, pl.SlotIndex, pl.Unit = model.PlReserved, hid, &slot, unit
	return model.Lease{Hid: hid, SlotIndex: slot, PlacementID: id, Epoch: 1, Holder: holder, Unit: unit}, nil
}

func (f *fakeStore) Renew(_ context.Context, hb agent.Heartbeat, _ time.Time) (model.RenewResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewed = append(f.renewed, hb)
	return f.renew, f.renewErr
}

func (f *fakeStore) Expire(context.Context, time.Time) ([]model.Lease, error) {
	return nil, errUnexpected
}

func (f *fakeStore) Release(_ context.Context, id, reason string, _ *int, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, releaseCall{id, reason})
	if f.releaseErr != nil {
		return f.releaseErr
	}
	if pl, ok := f.placements[id]; ok {
		switch reason {
		case "failed", "unit_absent":
			pl.State = model.PlFailed
		case "cancelled":
			pl.State = model.PlCancelled
		case "preempted":
			pl.State = model.PlPreempted
		default:
			pl.State = model.PlExited
		}
	}
	return nil
}

func (f *fakeStore) SetPlacementState(_ context.Context, id, state string, now time.Time, launch *agent.LaunchResult) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states = append(f.states, stateCall{id, state, launch})
	pl, ok := f.placements[id]
	if !ok {
		return model.ErrNotFound
	}
	pl.State = state
	if launch != nil {
		pl.Launch = launch
	}
	if state == model.PlRunning {
		t := now
		pl.StartedAt = &t
	}
	return nil
}

func (f *fakeStore) Placement(_ context.Context, id string) (model.Placement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pl, ok := f.placements[id]
	if !ok {
		return model.Placement{}, model.ErrNotFound
	}
	return *pl, nil
}

func (f *fakeStore) Placements(_ context.Context, states []string, limit int) ([]model.Placement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.placementLimits = append(f.placementLimits, limit)
	f.placementStates = append(f.placementStates, append([]string(nil), states...))
	var out []model.Placement
	for _, id := range f.order {
		pl := f.placements[id]
		if len(states) > 0 {
			match := false
			for _, s := range states {
				match = match || s == pl.State
			}
			if !match {
				continue
			}
		}
		out = append(out, *pl)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *fakeStore) MarkOffline(context.Context, time.Time) ([]string, error) {
	return nil, errUnexpected
}

func (f *fakeStore) ReplaceSessions(_ context.Context, hid string, body model.SessionsBody, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.replaceErr != nil {
		return f.replaceErr
	}
	f.replaced = append(f.replaced, body)
	return nil
}

func (f *fakeStore) Sessions(_ context.Context, hid string, _ time.Time) ([]model.Session, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[hid], f.stale[hid], nil
}

// InsertLedger upserts by placement_id like the real store, and records every
// call so a test can tell "one row" from "one call".
func (f *fakeStore) InsertLedger(_ context.Context, row model.LedgerRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ledgerCalls++
	if f.ledgerErr != nil {
		return f.ledgerErr
	}
	for i := range f.ledger {
		if f.ledger[i].PlacementID == row.PlacementID {
			f.ledger[i] = row
			return nil
		}
	}
	f.ledger = append(f.ledger, row)
	return nil
}

func (f *fakeStore) Ledger(context.Context, int) ([]model.LedgerRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.LedgerRow(nil), f.ledger...), nil
}
func (f *fakeStore) Close() error { return nil }

// fakePlacer returns a scripted Decision and records its inputs.
type fakePlacer struct {
	dec   model.Decision
	reqs  []model.Request
	nows  []time.Time
	snaps [][]model.HostSnapshot
}

func (p *fakePlacer) Decide(snaps []model.HostSnapshot, req model.Request, now time.Time) model.Decision {
	p.snaps = append(p.snaps, snaps)
	p.reqs = append(p.reqs, req)
	p.nows = append(p.nows, now)
	d := p.dec
	d.At = now
	return d
}

// fakeLauncher returns scripted results; it records every spec it is given.
type fakeLauncher struct {
	res     agent.LaunchResult
	err     error
	specs   []agent.LaunchSpec
	hosts   []string
	stopped []string
}

func (l *fakeLauncher) Launch(_ context.Context, h model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	l.specs = append(l.specs, spec)
	l.hosts = append(l.hosts, h.Hid)
	return l.res, l.err
}

func (l *fakeLauncher) Stop(_ context.Context, _ model.Host, kind, placementID string) error {
	l.stopped = append(l.stopped, kind+"-"+placementID)
	return nil
}

// dryLauncher adds DryRunLauncher; dry calls are recorded apart from Launch.
type dryLauncher struct {
	fakeLauncher
	dryRes   agent.LaunchResult
	dryErr   error
	drySpecs []agent.LaunchSpec
}

func (l *dryLauncher) LaunchDryRun(_ context.Context, _ model.Host, spec agent.LaunchSpec) (agent.LaunchResult, error) {
	l.drySpecs = append(l.drySpecs, spec)
	return l.dryRes, l.dryErr
}

// fakeRunner scripts agent.Runner for ExecWhois.
type fakeRunner struct {
	out   []byte
	err   error
	calls [][]string
}

func (r *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	return r.out, r.err
}

var (
	t0 = time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)

	whoisTable = StaticWhois{
		"198.51.100.2": {Name: "studio-host-2", Tags: []string{"tag:agent-host"}, IP: "198.51.100.2"},
		"198.51.100.1": {Name: "studio-host", Tags: []string{"tag:agent-host"}, IP: "198.51.100.1"},
		"198.51.100.9": {Name: "laptop", Tags: []string{"tag:mobile"}, IP: "198.51.100.9"},
	}
)

const (
	addrNode2  = "198.51.100.2:41000"
	addrNode1  = "198.51.100.1:41000"
	addrMobile = "198.51.100.9:41000"
	addrNobody = "198.51.100.77:41000"
)

// rig wires a Server over the fakes with a pinned clock and flag on.
type rig struct {
	t        *testing.T
	store    *fakeStore
	placer   *fakePlacer
	launcher model.Launcher
	srv      *Server
	h        http.Handler
	evidence []model.Placement
	logs     []string
}

func newRig(t *testing.T, l model.Launcher) *rig {
	t.Helper()
	r := &rig{t: t, store: newFakeStore(), placer: &fakePlacer{}, launcher: l}
	r.store.hosts["node-2"] = model.Host{Hid: "node-2", RegistryName: "studio-host-2", Tag: model.TagAgentHost, State: model.HostActive}
	r.srv = &Server{
		Store: r.store, Launcher: l, Placer: r.placer, Whois: whoisTable,
		Services: NewServicesFile(t.TempDir() + "/absent.json"),
		Now:      func() time.Time { return t0 },
		Flag:     func() bool { return true },
		Rand:     bytes.NewReader(bytes.Repeat([]byte{0x5a}, 4096)),
		Evidence: func(p model.Placement) { r.evidence = append(r.evidence, p) },
		Logf:     func(f string, a ...any) { r.logs = append(r.logs, fmt.Sprintf(f, a...)) },
	}
	r.h = r.srv.Handler()
	return r
}

// do issues one request through the handler with RemoteAddr set.
func (r *rig) do(method, path, remote string, body any) *httptest.ResponseRecorder {
	r.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			r.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = remote
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body is not a JSON object: %v: %q", err, w.Body.String())
	}
	return m
}

func (f *fakeStore) RecordProviderSpend(context.Context, string, accounting.Report, time.Time) error {
	return errUnexpected
}

func (f *fakeStore) RecordJobExit(_ context.Context, _ string, r accounting.ExitReceipt, _ *model.HostSnapshot, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.jobExitErr[r.PlacementID]; ok {
		return err
	}
	return errUnexpected
}

func (f *fakeStore) AccountingMetrics(context.Context, time.Time) (accounting.Metrics, error) {
	return accounting.Metrics{}, errUnexpected
}
