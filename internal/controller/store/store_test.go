package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

var t0 = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "sub", "fcp.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func ensure(t *testing.T, s *Store, hid string) {
	t.Helper()
	rh := model.RegistryHost{Hid: hid, RegistryName: hid + "-reg", SSHAlias: hid, Platform: "linux"}
	if err := s.EnsureHost(context.Background(), rh, t0); err != nil {
		t.Fatalf("EnsureHost %s: %v", hid, err)
	}
}

func obs(axis, value string) probe.Label {
	return probe.Label{Axis: axis, Value: value, State: probe.StateObserved}
}

func unk(axis, reason string) probe.Label {
	return probe.Label{Axis: axis, State: probe.StateUnknown, Reason: reason}
}

func report(hid, tag string, seats int, at time.Time, labels ...probe.Label) agent.HostReport {
	return agent.HostReport{
		Schema: agent.SchemaHost,
		Hid:    hid,
		Tag:    tag,
		Report: probe.Report{
			Schema:     probe.Schema,
			Host:       hid,
			ObservedAt: at,
			Labels:     labels,
			Seats:      probe.Seats{Count: seats},
		},
	}
}

// activeHost registers hid, publishes the given seat count, verifies it and
// marks it active.
func activeHost(t *testing.T, s *Store, hid string, seats int) {
	t.Helper()
	ctx := context.Background()
	ensure(t, s, hid)
	if err := s.ApplyHostReport(ctx, report(hid, model.TagAgentHost, seats, t0, obs(probe.AxisCPU, "perf")), t0); err != nil {
		t.Fatalf("ApplyHostReport: %v", err)
	}
	v := t0
	if err := s.SetVerification(ctx, hid, &v, "digest-a", t0); err != nil {
		t.Fatalf("SetVerification: %v", err)
	}
	if err := s.SetHostState(ctx, hid, model.HostActive, "verified", t0); err != nil {
		t.Fatalf("SetHostState: %v", err)
	}
}

func newPlacement(id, state string, created time.Time) model.Placement {
	return model.Placement{
		PlacementID: id,
		Kind:        agent.KindJob,
		Request: model.Request{
			Schema: model.SchemaRun, Kind: agent.KindJob, Cmd: []string{"make", "ci"},
			Holder: "node-1/sess-a", Env: map[string]string{"REF_A": "plain-a"},
		},
		State:     state,
		Decision:  model.Decision{At: created, Reason: "test"},
		CreatedAt: created,
	}
}

func mustCreate(t *testing.T, s *Store, id, state string, created time.Time) {
	t.Helper()
	if err := s.CreatePlacement(context.Background(), newPlacement(id, state, created)); err != nil {
		t.Fatalf("CreatePlacement %s: %v", id, err)
	}
}

func mustAcquire(t *testing.T, s *Store, hid, id string, now time.Time) model.Lease {
	t.Helper()
	mustCreate(t, s, id, model.PlQueued, now)
	l, err := s.Acquire(context.Background(), hid, id, "node-1/sess-a", "job-"+id+".scope", now)
	if err != nil {
		t.Fatalf("Acquire %s: %v", id, err)
	}
	return l
}

func forceState(t *testing.T, s *Store, id, state string) {
	t.Helper()
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET state=? WHERE placement_id=?`, state, id); err != nil {
		t.Fatalf("forceState: %v", err)
	}
}

func TestOpenEmptyPath(t *testing.T) {
	if _, err := Open(context.Background(), ""); err == nil {
		t.Fatal("Open with empty path succeeded")
	}
}

func TestEnsureHost(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.EnsureHost(ctx, model.RegistryHost{}, t0); err == nil {
		t.Fatal("EnsureHost with empty hid succeeded")
	}
	ensure(t, s, "node-1")
	h, err := s.Host(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if h.State != model.HostUnverified || h.Tag != model.TagUnknown || h.VerifiedAt != nil || h.LastHeartbeat != nil {
		t.Fatalf("new host = %+v", h)
	}
	if h.RegistryName != "node-1-reg" || h.SSHAlias != "node-1" || !h.StateSince.Equal(t0) || h.StateReason != "registry" {
		t.Fatalf("new host fields = %+v", h)
	}

	// An existing row is never downgraded; only registry fields refresh.
	v := t0.Add(time.Minute)
	if err := s.SetVerification(ctx, "node-1", &v, "dg", t0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetHostState(ctx, "node-1", model.HostActive, "ok", t0); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureHost(ctx, model.RegistryHost{Hid: "node-1", RegistryName: "renamed", SSHAlias: "node-1b"}, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	h, _ = s.Host(ctx, "node-1")
	if h.State != model.HostActive || h.VerifiedAt == nil || h.RegistryName != "renamed" || h.SSHAlias != "node-1b" {
		t.Fatalf("after re-ensure = %+v", h)
	}
}

func TestHostNotFound(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, err := s.Host(ctx, "nope"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Host err = %v", err)
	}
	if _, err := s.Snapshot(ctx, "nope"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Snapshot err = %v", err)
	}
	v := t0
	if err := s.SetVerification(ctx, "nope", &v, "d", t0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("SetVerification err = %v", err)
	}
	if err := s.SetVerification(ctx, "nope", nil, "", t0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("SetVerification clear err = %v", err)
	}
	if err := s.SetHostState(ctx, "nope", model.HostActive, "x", t0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("SetHostState err = %v", err)
	}
	if err := s.ApplyHostReport(ctx, report("nope", model.TagAgentHost, 1, t0), t0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("ApplyHostReport err = %v", err)
	}
	if _, err := s.Renew(ctx, agent.Heartbeat{Hid: "nope"}, t0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Renew err = %v", err)
	}
}

func TestSetVerificationAndState(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	v := t0.Add(5 * time.Second)
	if err := s.SetVerification(ctx, "node-1", &v, "digest-1", t0); err != nil {
		t.Fatal(err)
	}
	h, _ := s.Host(ctx, "node-1")
	if h.VerifiedAt == nil || !h.VerifiedAt.Equal(v) || h.VerifyDigest != "digest-1" {
		t.Fatalf("verified host = %+v", h)
	}
	if err := s.SetVerification(ctx, "node-1", nil, "", t0); err != nil {
		t.Fatal(err)
	}
	h, _ = s.Host(ctx, "node-1")
	if h.VerifiedAt != nil || h.VerifyDigest != "" {
		t.Fatalf("cleared host = %+v", h)
	}
	if err := s.SetHostState(ctx, "node-1", "bogus", "x", t0); !errors.Is(err, model.ErrBadState) {
		t.Fatalf("bogus state err = %v", err)
	}
	later := t0.Add(time.Hour)
	if err := s.SetHostState(ctx, "node-1", model.HostDraining, "operator", later); err != nil {
		t.Fatal(err)
	}
	h, _ = s.Host(ctx, "node-1")
	if h.State != model.HostDraining || h.StateReason != "operator" || !h.StateSince.Equal(later) {
		t.Fatalf("state host = %+v", h)
	}
}

func TestApplyHostReportLabels(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	rep := report("node-1", model.TagAgentHost, 2, t0,
		obs(probe.AxisCPU, "perf"), obs(probe.AxisMem, "l"), obs(probe.AxisGPU, "cuda:24"))
	rep.Report.Facts = map[string]string{"agent_version": "0.1.0", "magicdns": "node-1.tail.example", "tailnet_ip": "198.51.100.1", "model": "x"}
	if err := s.ApplyHostReport(ctx, rep, t0); err != nil {
		t.Fatal(err)
	}
	sn, err := s.Snapshot(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if sn.Host.Tag != model.TagAgentHost || sn.Host.AgentVersion != "0.1.0" || sn.Host.MagicDNS != "node-1.tail.example" || sn.Host.TailnetIP != "198.51.100.1" {
		t.Fatalf("host = %+v", sn.Host)
	}
	if len(sn.Labels) != 3 || sn.Labels["cpu"].Value != "perf" || sn.Labels["gpu"].Value != "cuda:24" {
		t.Fatalf("labels = %+v", sn.Labels)
	}
	if !sn.Labels["cpu"].ObservedAt.Equal(t0) || len(sn.Labels["cpu"].ProbeDigest) != 16 {
		t.Fatalf("cpu label = %+v", sn.Labels["cpu"])
	}
	firstDigest := sn.Labels["cpu"].ProbeDigest

	// Second report: cpu changes, gpu goes unknown, mem is gone.
	t1 := t0.Add(time.Minute)
	rep2 := report("node-1", model.TagAgentHost, 2, t1, obs(probe.AxisCPU, "std"), unk(probe.AxisGPU, "no nvidia-smi"))
	if err := s.ApplyHostReport(ctx, rep2, t1); err != nil {
		t.Fatal(err)
	}
	sn, _ = s.Snapshot(ctx, "node-1")
	if len(sn.Labels) != 2 {
		t.Fatalf("labels after replace = %+v", sn.Labels)
	}
	if sn.Labels["cpu"].Value != "std" || !sn.Labels["cpu"].ObservedAt.Equal(t1) || sn.Labels["cpu"].ProbeDigest == firstDigest {
		t.Fatalf("cpu = %+v", sn.Labels["cpu"])
	}
	if sn.Labels["gpu"].Value != "unknown:no nvidia-smi" {
		t.Fatalf("gpu = %+v", sn.Labels["gpu"])
	}
	if _, ok := sn.Labels["mem"]; ok {
		t.Fatal("mem label survived the replace")
	}
	// A report without those facts leaves the earlier ones alone.
	if sn.Host.AgentVersion != "0.1.0" {
		t.Fatalf("agent version lost: %+v", sn.Host)
	}

	bad := report("node-1", model.TagAgentHost, 1, t1, probe.Label{Axis: "bogus", Value: "x", State: probe.StateObserved})
	if err := s.ApplyHostReport(ctx, bad, t1); err == nil {
		t.Fatal("bad axis accepted")
	}
	// The failed report rolled back: labels unchanged.
	sn, _ = s.Snapshot(ctx, "node-1")
	if len(sn.Labels) != 2 || sn.Labels["cpu"].Value != "std" {
		t.Fatalf("labels after rolled-back report = %+v", sn.Labels)
	}
}

func TestApplyHostReportTag(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	ensure(t, s, "node-2")

	// mobile on an active host -> state mobile.
	t1 := t0.Add(time.Minute)
	if err := s.ApplyHostReport(ctx, report("node-1", model.TagMobile, 1, t1, obs(probe.AxisHost, "mobile")), t1); err != nil {
		t.Fatal(err)
	}
	h, _ := s.Host(ctx, "node-1")
	if h.Tag != model.TagMobile || h.State != model.HostMobile || !h.StateSince.Equal(t1) {
		t.Fatalf("mobile host = %+v", h)
	}

	// tag:agent-host with probe label host=mobile transitions active host to state mobile.
	t2 := t1.Add(time.Minute)
	activeHost(t, s, "node-3", 1)
	if err := s.ApplyHostReport(ctx, report("node-3", model.TagAgentHost, 1, t2, obs(probe.AxisHost, "mobile")), t2); err != nil {
		t.Fatal(err)
	}
	h, _ = s.Host(ctx, "node-3")
	if h.State != model.HostMobile {
		t.Fatalf("host label mobile: state = %q, want mobile", h.State)
	}

	// mobile on a not-active host leaves its state alone.
	if err := s.ApplyHostReport(ctx, report("node-2", model.TagMobile, 1, t1), t1); err != nil {
		t.Fatal(err)
	}
	h, _ = s.Host(ctx, "node-2")
	if h.Tag != model.TagMobile || h.State != model.HostUnverified {
		t.Fatalf("node-2 = %+v", h)
	}

	// An unrecognised tag is stored as unknown.
	if err := s.ApplyHostReport(ctx, report("node-2", "svc", 1, t1), t1); err != nil {
		t.Fatal(err)
	}
	h, _ = s.Host(ctx, "node-2")
	if h.Tag != model.TagUnknown {
		t.Fatalf("node-2 tag = %q", h.Tag)
	}
}

func TestApplyHostReportSeatShrink(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 3)
	mustAcquire(t, s, "node-1", "p0", t0)
	mustAcquire(t, s, "node-1", "p1", t0)
	l2 := mustAcquire(t, s, "node-1", "p2", t0)
	if l2.SlotIndex != 2 {
		t.Fatalf("p2 slot = %d", l2.SlotIndex)
	}
	// Free slots 0 and 1; slot 2 stays leased.
	for _, id := range []string{"p0", "p1"} {
		if err := s.Release(ctx, id, "exited", nil, t0); err != nil {
			t.Fatal(err)
		}
	}
	sn, _ := s.Snapshot(ctx, "node-1")
	if len(sn.Seats) != 3 || sn.SeatsTotal != 3 || sn.SeatsFree != 2 {
		t.Fatalf("before shrink: seats=%d total=%d free=%d", len(sn.Seats), sn.SeatsTotal, sn.SeatsFree)
	}

	// Shrink to 2: slot 2 is leased -> retired and kept.
	if err := s.ApplyHostReport(ctx, report("node-1", model.TagAgentHost, 2, t0.Add(time.Minute)), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	sn, _ = s.Snapshot(ctx, "node-1")
	if len(sn.Seats) != 3 || !sn.Seats[2].Retired || sn.Seats[0].Retired || sn.Seats[1].Retired {
		t.Fatalf("after shrink to 2: %+v", sn.Seats)
	}
	if sn.SeatsTotal != 2 || sn.SeatsFree != 2 || len(sn.Leases) != 1 {
		t.Fatalf("after shrink to 2: total=%d free=%d leases=%d", sn.SeatsTotal, sn.SeatsFree, len(sn.Leases))
	}

	// Shrink to 1: slot 1 is free -> deleted; slot 2 stays retired.
	if err := s.ApplyHostReport(ctx, report("node-1", model.TagAgentHost, 1, t0.Add(2*time.Minute)), t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	sn, _ = s.Snapshot(ctx, "node-1")
	if len(sn.Seats) != 2 || sn.Seats[0].SlotIndex != 0 || sn.Seats[1].SlotIndex != 2 || !sn.Seats[1].Retired {
		t.Fatalf("after shrink to 1: %+v", sn.Seats)
	}
	// The retired seat is never leased: with slot 0 taken, there is no seat.
	mustCreate(t, s, "p3", model.PlQueued, t0)
	if _, err := s.Acquire(ctx, "node-1", "p3", "h", "job-p3.scope", t0); err != nil {
		t.Fatalf("slot 0 acquire: %v", err)
	}
	mustCreate(t, s, "p4", model.PlQueued, t0)
	if _, err := s.Acquire(ctx, "node-1", "p4", "h", "job-p4.scope", t0); !errors.Is(err, model.ErrNoSeat) {
		t.Fatalf("retired seat leased: %v", err)
	}

	// Release the retired slot's lease, then shrink to 0: free slot 0 stays leased (retired), 2 deleted.
	if err := s.Release(ctx, "p2", "exited", nil, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyHostReport(ctx, report("node-1", model.TagAgentHost, 0, t0.Add(3*time.Minute)), t0.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	sn, _ = s.Snapshot(ctx, "node-1")
	if len(sn.Seats) != 1 || sn.Seats[0].SlotIndex != 0 || !sn.Seats[0].Retired {
		t.Fatalf("after shrink to 0: %+v", sn.Seats)
	}

	// Growing again un-retires the seat.
	if err := s.ApplyHostReport(ctx, report("node-1", model.TagAgentHost, 2, t0.Add(4*time.Minute)), t0.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	sn, _ = s.Snapshot(ctx, "node-1")
	if len(sn.Seats) != 2 || sn.Seats[0].Retired || sn.Seats[1].Retired {
		t.Fatalf("after regrow: %+v", sn.Seats)
	}
}

func TestSnapshots(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if got, err := s.Snapshots(ctx); err != nil || len(got) != 0 {
		t.Fatalf("empty Snapshots = %v, %v", got, err)
	}
	activeHost(t, s, "node-2", 2)
	activeHost(t, s, "node-1", 3)
	ensure(t, s, "wrk1")
	mustAcquire(t, s, "node-1", "p0", t0)
	if _, err := s.Renew(ctx, agent.Heartbeat{Hid: "node-1", Load1: 1.5, NProc: 16}, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	all, err := s.Snapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Host.Hid != "node-1" || all[1].Host.Hid != "node-2" || all[2].Host.Hid != "wrk1" {
		t.Fatalf("order = %v", []string{all[0].Host.Hid, all[1].Host.Hid, all[2].Host.Hid})
	}
	if all[0].SeatsFree != 2 || all[0].SeatsTotal != 3 || all[0].Load1 != 1.5 || all[0].NProc != 16 || len(all[0].Leases) != 1 {
		t.Fatalf("node-1 snapshot = %+v", all[0])
	}
	if all[1].SeatsFree != 2 || all[2].SeatsFree != 0 || len(all[2].Seats) != 0 {
		t.Fatalf("others = %+v / %+v", all[1], all[2])
	}
}

func TestMarkOffline(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 1)
	activeHost(t, s, "node-2", 1) // draining below
	activeHost(t, s, "node-3", 1) // never heartbeats
	activeHost(t, s, "mob", 1)    // mobile: untouched
	ensure(t, s, "unv")           // unverified: untouched
	if err := s.SetHostState(ctx, "node-2", model.HostDraining, "op", t0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetHostState(ctx, "mob", model.HostMobile, "tag", t0); err != nil {
		t.Fatal(err)
	}
	for _, hid := range []string{"node-1", "node-2", "mob"} {
		if _, err := s.Renew(ctx, agent.Heartbeat{Hid: hid}, t0); err != nil {
			t.Fatal(err)
		}
	}
	// Exactly 90 s after the heartbeat is not offline; node-3 never beat.
	got, err := s.MarkOffline(ctx, t0.Add(90*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "node-3" {
		t.Fatalf("at 90s: %v", got)
	}
	h, _ := s.Host(ctx, "node-1")
	if h.State != model.HostActive {
		t.Fatalf("node-1 at 90s = %s", h.State)
	}
	// 91 s: node-1 and the draining node-2 go offline; mobile and unverified stay.
	now := t0.Add(91 * time.Second)
	got, err = s.MarkOffline(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "node-1" || got[1] != "node-2" {
		t.Fatalf("at 91s: %v", got)
	}
	h, _ = s.Host(ctx, "node-1")
	if h.State != model.HostOffline || h.StateReason != "no heartbeat" || !h.StateSince.Equal(now) {
		t.Fatalf("node-1 = %+v", h)
	}
	for _, hid := range []string{"mob", "unv"} {
		h, _ = s.Host(ctx, hid)
		if h.State == model.HostOffline {
			t.Fatalf("%s went offline", hid)
		}
	}
	// Idempotent: nothing left to mark.
	got, _ = s.MarkOffline(ctx, now.Add(time.Hour))
	if len(got) != 0 {
		t.Fatalf("second pass: %v", got)
	}
}

func TestReopenKeepsRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fcp.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ensure(t, s, "node-1")
	if err := s.ApplyHostReport(ctx, report("node-1", model.TagAgentHost, 2, t0, obs(probe.AxisCPU, "perf")), t0); err != nil {
		t.Fatal(err)
	}
	l := mustAcquire(t, s, "node-1", "p0", t0)
	body := model.SessionsBody{
		Schema: model.SchemaSessions, Host: "node-1", ObservedAt: t0,
		Sessions: []model.Session{{SessionID: "s1", Tool: "claude", Inbox: "uds", SeenAt: t0}},
	}
	if err := s.ReplaceSessions(ctx, "node-1", body, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLedger(ctx, model.LedgerRow{PlacementID: "p0", Kind: "job", Hid: "node-1", Unit: "job-p0.scope"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	sn, err := s2.Snapshot(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if sn.Labels["cpu"].Value != "perf" || len(sn.Seats) != 2 || len(sn.Leases) != 1 || sn.Leases[0].Epoch != l.Epoch {
		t.Fatalf("reopened snapshot = %+v", sn)
	}
	p, err := s2.Placement(ctx, "p0")
	if err != nil || p.State != model.PlReserved || p.Hid != "node-1" {
		t.Fatalf("reopened placement = %+v, %v", p, err)
	}
	ses, stale, err := s2.Sessions(ctx, "node-1", t0)
	if err != nil || len(ses) != 1 || stale {
		t.Fatalf("reopened sessions = %v stale=%v err=%v", ses, stale, err)
	}
	led, err := s2.Ledger(ctx, 10)
	if err != nil || len(led) != 1 || led[0].PlacementID != "p0" {
		t.Fatalf("reopened ledger = %v, %v", led, err)
	}
	// Epochs survive the reopen too: release and re-acquire the same slot.
	if err := s2.Release(ctx, "p0", "exited", nil, t0); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s2, "p1", model.PlQueued, t0)
	l2, err := s2.Acquire(ctx, "node-1", "p1", "h", "job-p1.scope", t0)
	if err != nil || l2.SlotIndex != 0 || l2.Epoch != l.Epoch+1 {
		t.Fatalf("re-acquire after reopen = %+v, %v", l2, err)
	}
}
