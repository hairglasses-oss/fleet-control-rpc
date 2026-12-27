package store

import (
	"context"
	"strings"
	"testing"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// foldRegistry mirrors the rename: workstation-beta became studio-host-6.
func foldRegistry() []model.RegistryHost {
	return []model.RegistryHost{
		{Hid: "studio-host-6", RegistryName: "studio-host-6", SSHAlias: "studio-host-6", Aliases: []string{"workstation-beta", "Mac-Glasses"}},
		{Hid: "node-1", RegistryName: "studio-host", SSHAlias: "node-1", Aliases: []string{"studio-host-1"}},
	}
}

// staleHost registers hid and gives it labels, seats, facts, a lease epoch
// row, a sessions_meta row and an iperf3 sample, so a fold has dependents to
// remove. It holds no heartbeat, verification, lease or placement.
func staleHost(t *testing.T, s *Store, hid string) {
	t.Helper()
	ctx := context.Background()
	ensure(t, s, hid)
	if err := s.ApplyHostReport(ctx, report(hid, model.TagUnknown, 2, t0, obs(probe.AxisCPU, "std")), t0); err != nil {
		t.Fatalf("ApplyHostReport: %v", err)
	}
	for _, q := range []string{
		`INSERT OR REPLACE INTO fleet_host_facts (hid, facts_json) VALUES ('` + hid + `', '{}')`,
		`INSERT INTO fleet_lease_epochs (hid, slot_index, last_epoch) VALUES ('` + hid + `', 0, 3)`,
		`INSERT INTO fleet_sessions_meta (hid, observed_at, received_at) VALUES ('` + hid + `', '` + ts(t0) + `', '` + ts(t0) + `')`,
		`INSERT INTO iperf3_samples (host, peer, mbps, at) VALUES ('` + hid + `', 'node-1', 900, '` + ts(t0) + `')`,
	} {
		if _, err := s.DB().Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func count(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func dependents(t *testing.T, s *Store, hid string) int {
	t.Helper()
	n := 0
	for _, q := range []string{
		`SELECT COUNT(*) FROM fleet_hosts WHERE hid=?`,
		`SELECT COUNT(*) FROM fleet_host_labels WHERE hid=?`,
		`SELECT COUNT(*) FROM fleet_host_seats WHERE hid=?`,
		`SELECT COUNT(*) FROM fleet_host_facts WHERE hid=?`,
		`SELECT COUNT(*) FROM fleet_lease_epochs WHERE hid=?`,
		`SELECT COUNT(*) FROM fleet_sessions_meta WHERE hid=?`,
		`SELECT COUNT(*) FROM iperf3_samples WHERE host=?`,
	} {
		n += count(t, s, q, hid)
	}
	return n
}

func fold(t *testing.T, s *Store) map[string]FoldResult {
	t.Helper()
	res, err := s.FoldRegistryAliases(context.Background(), foldRegistry(), t0)
	if err != nil {
		t.Fatalf("FoldRegistryAliases: %v", err)
	}
	by := map[string]FoldResult{}
	for _, r := range res {
		by[r.Hid] = r
	}
	return by
}

func TestFoldCleanAliasRow(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "studio-host-6")
	staleHost(t, s, "workstation-beta")
	if got := dependents(t, s, "workstation-beta"); got != 8 {
		t.Fatalf("setup: %d stale rows, want 8", got)
	}
	r := fold(t, s)["workstation-beta"]
	if r.Action != FoldFolded || r.Canonical != "studio-host-6" {
		t.Fatalf("result = %+v", r)
	}
	if got := dependents(t, s, "workstation-beta"); got != 0 {
		t.Fatalf("%d stale rows remain after fold", got)
	}
	if _, err := s.Host(context.Background(), "studio-host-6"); err != nil {
		t.Fatalf("canonical row gone: %v", err)
	}
	// Idempotent: a second pass reports nothing for it.
	if _, ok := fold(t, s)["workstation-beta"]; ok {
		t.Fatal("second fold still sees workstation-beta")
	}
}

func TestFoldKeptHeartbeat(t *testing.T) {
	s := newStore(t)
	staleHost(t, s, "workstation-beta")
	if _, err := s.DB().Exec(`UPDATE fleet_hosts SET heartbeat_at=? WHERE hid='workstation-beta'`, ts(t0)); err != nil {
		t.Fatal(err)
	}
	assertKept(t, s, "workstation-beta", "heartbeat")
}

func TestFoldKeptVerified(t *testing.T) {
	s := newStore(t)
	staleHost(t, s, "workstation-beta")
	v := t0
	if err := s.SetVerification(context.Background(), "workstation-beta", &v, "dg", t0); err != nil {
		t.Fatal(err)
	}
	assertKept(t, s, "workstation-beta", "verified")
}

func TestFoldKeptPlacement(t *testing.T) {
	s := newStore(t)
	staleHost(t, s, "workstation-beta")
	// A finished placement counts: any state is history.
	mustCreate(t, s, "p-old", model.PlQueued, t0)
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET hid='workstation-beta', state='EXITED' WHERE placement_id='p-old'`); err != nil {
		t.Fatal(err)
	}
	assertKept(t, s, "workstation-beta", "placements")
}

func TestFoldKeptLease(t *testing.T) {
	s := newStore(t)
	staleHost(t, s, "workstation-beta")
	mustAcquire(t, s, "workstation-beta", "p-live", t0)
	// Drop the placement link so only the lease row blocks the fold.
	if _, err := s.DB().Exec(`UPDATE fleet_placements SET hid=NULL WHERE placement_id='p-live'`); err != nil {
		t.Fatal(err)
	}
	r := assertKept(t, s, "workstation-beta", "lease")
	if strings.Contains(r.Reason, "placements") {
		t.Fatalf("placement should be unlinked, reason = %q", r.Reason)
	}
}

func assertKept(t *testing.T, s *Store, hid, reason string) FoldResult {
	t.Helper()
	before := dependents(t, s, hid)
	r := fold(t, s)[hid]
	if r.Action != FoldKept || r.Canonical != "studio-host-6" || !strings.Contains(r.Reason, reason) {
		t.Fatalf("result = %+v, want kept for %q", r, reason)
	}
	if after := dependents(t, s, hid); after != before {
		t.Fatalf("kept row changed: %d -> %d rows", before, after)
	}
	return r
}

func TestFoldUnregisteredLeftAlone(t *testing.T) {
	s := newStore(t)
	staleHost(t, s, "old-box")
	before := dependents(t, s, "old-box")
	r := fold(t, s)["old-box"]
	if r.Action != FoldUnregistered || r.Canonical != "" {
		t.Fatalf("result = %+v", r)
	}
	if after := dependents(t, s, "old-box"); after != before {
		t.Fatalf("unregistered row changed: %d -> %d", before, after)
	}
}

func TestFoldCaseInsensitiveAlias(t *testing.T) {
	s := newStore(t)
	staleHost(t, s, "Workstation-Beta") // alias "workstation-beta"
	staleHost(t, s, "workstation-beta") // alias "Mac-Glasses"
	staleHost(t, s, "STUDIO-HOST")      // registry_name "studio-host" of node-1
	res := fold(t, s)
	for hid, canon := range map[string]string{"Workstation-Beta": "studio-host-6", "workstation-beta": "studio-host-6", "STUDIO-HOST": "node-1"} {
		if r := res[hid]; r.Action != FoldFolded || r.Canonical != canon {
			t.Fatalf("%s: result = %+v", hid, r)
		}
		if got := dependents(t, s, hid); got != 0 {
			t.Fatalf("%s: %d rows remain", hid, got)
		}
	}
}

func TestFoldNeverTouchesRegistryHid(t *testing.T) {
	s := newStore(t)
	// node-1 is a registry hid even though "studio-host-1" aliases it; give a
	// second registry entry an alias equal to node-1 to prove a registry hid wins.
	reg := append(foldRegistry(), model.RegistryHost{Hid: "node-9", RegistryName: "node-9", Aliases: []string{"node-1"}})
	staleHost(t, s, "node-1")
	staleHost(t, s, "studio-host-6")
	before := dependents(t, s, "node-1") + dependents(t, s, "studio-host-6")
	res, err := s.FoldRegistryAliases(context.Background(), reg, t0)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Hid == "node-1" || r.Hid == "studio-host-6" {
			t.Fatalf("registry hid reported: %+v", r)
		}
	}
	if after := dependents(t, s, "node-1") + dependents(t, s, "studio-host-6"); after != before {
		t.Fatalf("registry rows changed: %d -> %d", before, after)
	}
}

func TestFoldAmbiguousAliasKept(t *testing.T) {
	s := newStore(t)
	staleHost(t, s, "shared")
	reg := []model.RegistryHost{
		{Hid: "a", RegistryName: "a", Aliases: []string{"shared"}},
		{Hid: "b", RegistryName: "b", Aliases: []string{"shared"}},
	}
	res, err := s.FoldRegistryAliases(context.Background(), reg, t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Action != FoldKept || !strings.Contains(res[0].Reason, "ambiguous") {
		t.Fatalf("result = %+v", res)
	}
}
