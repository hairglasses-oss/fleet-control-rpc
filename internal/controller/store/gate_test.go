package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const gateSHA = "0123456789abcdef0123456789abcdef01234567"

func gatePlacement(t *testing.T, s *Store, id string) {
	t.Helper()
	p := newPlacement(id, model.PlQueued, t0)
	p.Kind = "job"
	p.Request.Kind = "job"
	p.Request.GateRepo, p.Request.GateHead = "/srv/example/repo", gateSHA
	if err := s.CreatePlacement(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(context.Background(), "node-1", id, "node-1/sess-a", "job-"+id+".scope", t0); err != nil {
		t.Fatal(err)
	}
	forceState(t, s, id, model.PlRunning)
}

func gateReceipt(id string, g *accounting.Gate) accounting.ExitReceipt {
	return accounting.ExitReceipt{
		Schema: accounting.ExitSchema, PlacementID: id, Unit: "job-" + id + ".scope",
		StartedAt: t0, EndedAt: t0.Add(time.Minute), ExitCode: 0, Gate: g,
	}
}

func TestGateReceiptRecordedAndShown(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 2)
	gatePlacement(t, s, "gate-job")
	if g, err := s.JobGate(ctx, "gate-job"); g != nil || err != nil {
		t.Fatalf("before the receipt: %+v %v", g, err)
	}
	want := &accounting.Gate{Repo: "/srv/example/repo", Head: gateSHA, Log: "/state/gate-logs/gate-job.log"}
	if err := s.RecordJobExit(ctx, "node-1", gateReceipt("gate-job", want), nil, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	g, err := s.JobGate(ctx, "gate-job")
	if err != nil || g == nil || *g != *want {
		t.Fatalf("JobGate = %+v %v", g, err)
	}
}

func TestGateReceiptFencedToRequest(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	activeHost(t, s, "node-1", 4)
	other := "abcdef0123456789abcdef0123456789abcdef01"
	cases := map[string]*accounting.Gate{
		"no gate block": nil,
		"another head":  {Repo: "/srv/example/repo", Head: other, Log: "/s/gate-logs/x.log"},
		"another repo":  {Repo: "/var/lib/fleet/other", Head: gateSHA, Log: "/s/gate-logs/x.log"},
	}
	i := 0
	for name, g := range cases {
		id := "gate-fence-" + string(rune('a'+i))
		i++
		gatePlacement(t, s, id)
		if err := s.RecordJobExit(ctx, "node-1", gateReceipt(id, g), nil, t0.Add(2*time.Minute)); !errors.Is(err, model.ErrConflict) {
			t.Errorf("%s: err = %v, want ErrConflict", name, err)
		}
	}
	// A plain job's receipt may not carry a gate block either.
	mustAcquire(t, s, "node-1", "plain-job", t0)
	forceState(t, s, "plain-job", model.PlRunning)
	g := &accounting.Gate{Repo: "/srv/example/repo", Head: gateSHA, Log: "/s/gate-logs/x.log"}
	if err := s.RecordJobExit(ctx, "node-1", gateReceipt("plain-job", g), nil, t0.Add(2*time.Minute)); !errors.Is(err, model.ErrConflict) {
		t.Errorf("plain job with gate block: err = %v, want ErrConflict", err)
	}
}
