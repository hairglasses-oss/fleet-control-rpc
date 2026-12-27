package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const dShaA = "6789abcdef0123456789abcdef0123456789abcd"

func deployCols(t *testing.T, s *Store) map[string]bool {
	t.Helper()
	rows, err := s.db.Query(`PRAGMA table_info(fleet_hosts)`)
	if err != nil {
		t.Fatal(err)
	}
	cols := map[string]bool{}
	if err := collect(rows, func() error {
		var id, nn, pk int
		var name, typ string
		var def any
		if err := rows.Scan(&id, &name, &typ, &nn, &def, &pk); err != nil {
			return err
		}
		cols[name] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return cols
}

// TestDeployMigrationIdempotent: a store created before the deploy_* columns
// gains them on Open, keeps its rows (deploy nil), and reopening twice more
// changes nothing and does not fail.
func TestDeployMigrationIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fcp.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ensure(t, s, "node-1")
	for _, c := range deployColumns {
		if _, err := s.db.Exec(`ALTER TABLE fleet_hosts DROP COLUMN ` + c[0]); err != nil {
			t.Fatalf("drop %s: %v", c[0], err)
		}
	}
	if cols := deployCols(t, s); cols["deploy_state"] || cols["deploy_sha"] {
		t.Fatal("columns still present after drop")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		s, err = Open(ctx, path)
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		cols := deployCols(t, s)
		for _, c := range deployColumns {
			if !cols[c[0]] {
				t.Fatalf("open #%d: column %s missing", i, c[0])
			}
		}
		h, err := getHost(ctx, s.db, "node-1")
		if err != nil || h.Deploy != nil {
			t.Fatalf("open #%d: legacy row %+v %v", i, h.Deploy, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func dFacts(state, sha, committed, timer, trigger string) map[string]string {
	f := map[string]string{"deploy.scripts_state": state, "deploy.timer_active": timer}
	if sha != "" {
		f["deploy.scripts_sha"] = sha
	}
	if committed != "" {
		f["deploy.scripts_committed_at"] = committed
	}
	if trigger != "" {
		f["deploy.timer_last_trigger"] = trigger
	}
	return f
}

// TestDeployFactsPersisted: observed, absent and error readings round-trip
// through ApplyHostReport and Snapshots; a report without deploy facts, an
// unknown state, an older reading and an observed one without a real sha do
// not corrupt the stored reading.
func TestDeployFactsPersisted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ensure(t, s, "node-1")
	now := time.Date(2026, 11, 10, 20, 0, 0, 0, time.UTC)
	apply := func(f map[string]string, at time.Time) {
		t.Helper()
		rep := report("node-1", model.TagAgentHost, 1, at)
		rep.Report.Facts = f
		if err := s.ApplyHostReport(ctx, rep, at); err != nil {
			t.Fatal(err)
		}
	}
	get := func() *model.DeployObservation {
		t.Helper()
		sn, err := s.Snapshots(ctx)
		if err != nil || len(sn) != 1 {
			t.Fatalf("snapshots %v %v", sn, err)
		}
		return sn[0].Host.Deploy
	}
	if d := get(); d != nil {
		t.Fatalf("never reported: %+v", d)
	}
	apply(dFacts("observed", dShaA, "2026-11-10T19:39:33Z", "active", "2026-11-10T19:48:07Z"), now)
	d := get()
	if d == nil || d.State != "observed" || d.Sha != dShaA || d.Timer != "active" || !d.ObservedAt.Equal(now) ||
		d.CommittedAt == nil || !d.CommittedAt.Equal(time.Date(2026, 11, 10, 19, 39, 33, 0, time.UTC)) ||
		d.LastTrigger == nil || !d.LastTrigger.Equal(time.Date(2026, 11, 10, 19, 48, 7, 0, time.UTC)) {
		t.Fatalf("observed: %+v", d)
	}
	// No deploy facts / unknown state: the reading stays.
	apply(map[string]string{"net.iperf3_state": "skipped"}, now.Add(time.Minute))
	apply(map[string]string{"deploy.scripts_state": "wibble"}, now.Add(time.Minute))
	if d := get(); d == nil || d.Sha != dShaA || !d.ObservedAt.Equal(now) {
		t.Fatalf("untouched reading changed: %+v", d)
	}
	// An older report (out of order) is ignored.
	apply(dFacts("absent", "", "", "absent", ""), now.Add(-time.Hour))
	if d := get(); d.State != "observed" {
		t.Fatalf("older reading applied: %+v", d)
	}
	// A bad sha or a path-looking sha makes the observation an error, with no sha stored.
	for _, bad := range []string{"not-a-sha", "/home/user/repo", strings.Repeat("g", 40), dShaA[:12]} {
		apply(dFacts("observed", bad, "2026-11-10T19:39:33Z", "active", ""), now.Add(2*time.Minute))
		d := get()
		if d.State != "error" || d.Sha != "" || d.CommittedAt != nil {
			t.Fatalf("bad sha %q stored: %+v", bad, d)
		}
	}
	// absent drops sha and commit time; a junk timer value is "unknown".
	apply(dFacts("absent", dShaA, "2026-11-10T19:39:33Z", "/home/x/evil", "yesterday"), now.Add(3*time.Minute))
	d = get()
	if d.State != "absent" || d.Sha != "" || d.CommittedAt != nil || d.Timer != "unknown" || d.LastTrigger != nil {
		t.Fatalf("absent: %+v", d)
	}
	// A report time from the future is clamped to the controller clock.
	rep := report("node-1", model.TagAgentHost, 1, now.Add(48*time.Hour))
	rep.Report.Facts = dFacts("observed", dShaA, "", "active", "")
	if err := s.ApplyHostReport(ctx, rep, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d := get(); d.State != "observed" || !d.ObservedAt.Equal(now.Add(4*time.Minute)) || d.CommittedAt != nil {
		t.Fatalf("future clamp: %+v", d)
	}
}
