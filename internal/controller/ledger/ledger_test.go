package ledger

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

var (
	t0   = time.Date(2026, 11, 8, 1, 30, 0, 0, time.UTC)
	end  = t0.Add(90 * time.Minute)
	slot = 1
)

func labels(kv ...string) map[string]model.Label {
	m := map[string]model.Label{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = model.Label{Axis: kv[i], Value: kv[i+1], ObservedAt: t0}
	}
	return m
}

func snapOf(hid string, kv ...string) *model.HostSnapshot {
	return &model.HostSnapshot{Host: model.Host{Hid: hid}, Labels: labels(kv...)}
}

func placement(state string, started *time.Time) model.Placement {
	return model.Placement{
		PlacementID: "01JTESTPLACEMENT0000000000", Kind: "agent", Hid: "node-2", SlotIndex: &slot,
		Unit: "agent-01JTESTPLACEMENT0000000000", State: state, StartedAt: started,
		Request: model.Request{Kind: "agent", Holder: "node-1/api-worker", Cmd: []string{"claude", "--resume"}},
	}
}

func fp(v float64) *float64 { return &v }

func approx(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return math.Abs(*a-*b) < 1e-9
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestRowForTable(t *testing.T) {
	started := t0
	exit3 := 3
	tests := []struct {
		name     string
		p        model.Placement
		snap     *model.HostSnapshot
		wantRate *float64
		wantCost *float64
		started  bool
		exit     *int
		pre      bool
		st       []string
		cpu      string
	}{
		{
			name: "dry-run cancelled has no start and no cost",
			p:    placement(model.PlCancelled, nil),
			snap: snapOf("node-2", "cpu", "perf", "mem", "xl", "gpu", "cuda:24", "host", "alwayson", "net", "direct", "st", "local,home"),
			// Rate is known from the labels; cost needs a start time.
			wantRate: fp(1.20), wantCost: nil, started: false, st: []string{"local", "home"}, cpu: "perf",
		},
		{
			name: "running then exited costs rate times hours",
			p: func() model.Placement {
				p := placement(model.PlExited, &started)
				p.ExitCode = &exit3
				return p
			}(),
			snap:     snapOf("node-2", "cpu", "std", "mem", "l", "gpu", "none"),
			wantRate: fp(0.45), wantCost: nil, started: true, exit: &exit3, st: []string{}, cpu: "std",
		},
		{
			name:     "cpu low on battery adds the surcharge",
			p:        placement(model.PlExited, &started),
			snap:     snapOf("node-2", "cpu", "low", "mem", "m"),
			wantRate: fp(0.75), wantCost: nil, started: true, st: []string{}, cpu: "low",
		},
		{
			name:     "unknown class combination has no rate and no cost",
			p:        placement(model.PlExited, &started),
			snap:     snapOf("node-2", "cpu", "perf", "mem", "m", "gpu", "none"),
			wantRate: nil, wantCost: nil, started: true, st: []string{}, cpu: "perf",
		},
		{
			name:     "perf and xl without cuda is not the workstation rate",
			p:        placement(model.PlExited, &started),
			snap:     snapOf("node-2", "cpu", "perf", "mem", "xl", "gpu", "none"),
			wantRate: nil, wantCost: nil, started: true, st: []string{}, cpu: "perf",
		},
		{
			name:     "no snapshot at all",
			p:        placement(model.PlFailed, nil),
			snap:     nil,
			wantRate: nil, wantCost: nil, started: false, st: []string{}, cpu: "<nil>",
		},
		{
			name:     "probe-unknown labels are nil, not a class",
			p:        placement(model.PlExited, &started),
			snap:     snapOf("node-2", "cpu", "unknown:probe failed", "mem", "l", "st", "unknown:no mounts"),
			wantRate: nil, wantCost: nil, started: true, st: []string{}, cpu: "<nil>",
		},
		{
			name:     "preempted state sets the flag",
			p:        placement(model.PlPreempted, &started),
			snap:     snapOf("node-2", "cpu", "std", "mem", "l"),
			wantRate: fp(0.45), wantCost: nil, started: true, pre: true, st: []string{}, cpu: "std",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			row := RowFor(tc.p, tc.snap, end)
			if row.PlacementID != tc.p.PlacementID || row.Kind != "agent" || row.Hid != "node-2" || row.Unit != tc.p.Unit {
				t.Errorf("identity columns: %+v", row)
			}
			if row.EndedAt == nil || !row.EndedAt.Equal(end) {
				t.Errorf("ended_at %v, want %v", row.EndedAt, end)
			}
			if (row.StartedAt != nil) != tc.started {
				t.Errorf("started_at %v, want present=%v", row.StartedAt, tc.started)
			}
			if !approx(row.HostRateUSDH, tc.wantRate) {
				t.Errorf("rate %v, want %v", row.HostRateUSDH, tc.wantRate)
			}
			if !approx(row.CostUSD, tc.wantCost) {
				t.Errorf("cost %v, want %v", row.CostUSD, tc.wantCost)
			}
			if row.ModelSpendUSD != nil {
				t.Errorf("model_spend_usd must stay nil, got %v", *row.ModelSpendUSD)
			}
			if (row.ExitCode == nil) != (tc.exit == nil) || (tc.exit != nil && *row.ExitCode != *tc.exit) {
				t.Errorf("exit_code %v, want %v", row.ExitCode, tc.exit)
			}
			if row.Preempted != tc.pre {
				t.Errorf("preempted %v, want %v", row.Preempted, tc.pre)
			}
			if got := str(row.CPUClass); got != tc.cpu {
				t.Errorf("cpu_class %s, want %s", got, tc.cpu)
			}
			if strings.Join(row.StClasses, "|") != strings.Join(tc.st, "|") || row.StClasses == nil {
				t.Errorf("st_classes %v, want %v (non-nil)", row.StClasses, tc.st)
			}
			if row.Requester == nil || *row.Requester != "node-1/api-worker" {
				t.Errorf("requester %v", row.Requester)
			}
			if row.BudgetUSD == nil || *row.BudgetUSD != model.DefaultBudgetUSD {
				t.Errorf("budget %v, want default %v", row.BudgetUSD, model.DefaultBudgetUSD)
			}
			if row.PreemptedBy != nil || row.AccountSlot != nil || row.CPUSeconds != nil || row.PeakRSSBytes != nil || row.IOBytes != nil {
				t.Errorf("columns with no source must be nil: %+v", row)
			}
		})
	}
}

func TestRowForBudgetFromRequest(t *testing.T) {
	p := placement(model.PlExited, nil)
	p.Request.BudgetUSD = 2.5
	row := RowFor(p, nil, end)
	if row.BudgetUSD == nil || *row.BudgetUSD != 2.5 {
		t.Errorf("budget %v, want 2.5", row.BudgetUSD)
	}
}

func TestRowForHidAndUnitFallbacks(t *testing.T) {
	p := placement(model.PlFailed, nil)
	p.Hid, p.Unit = "", ""
	p.Launch = &agent.LaunchResult{Unit: "agent-x.scope"}
	row := RowFor(p, snapOf("node-9"), end)
	if row.Hid != "node-9" || row.Unit != "agent-x.scope" {
		t.Errorf("hid %q unit %q", row.Hid, row.Unit)
	}
}

func TestRowForUnknownSpendRemainsUnknown(t *testing.T) {
	late := end.Add(time.Hour)
	row := RowFor(placement(model.PlExited, &late), snapOf("node-2", "cpu", "std", "mem", "l"), end)
	if row.CostUSD != nil {
		t.Errorf("cost %v, want unknown", row.CostUSD)
	}
}

// TestRowForLeaksNothingFromTheRequest is the red control for the rule that no
// ledger column carries a command line, an environment value or a path: every
// request field is filled with a marker and the marshalled row must contain none.
func TestRowForLeaksNothingFromTheRequest(t *testing.T) {
	started := t0
	p := placement(model.PlExited, &started)
	p.Request.Cmd = []string{"/usr/bin/MARKER-CMD", "--flag=MARKER-ARG"}
	p.Request.Cwd = "/home/example/work"
	p.Request.Env = map[string]string{"MARKER_ENV_KEY": "MARKER-ENV-VALUE"}
	p.Request.LockRepo = "MARKER-LOCK"
	p.Request.PreferHid = "MARKER-PREFER"
	p.Launch = &agent.LaunchResult{
		Unit: p.Unit, Argv: []string{"systemd-run", "MARKER-ARGV"}, SliceArgv: []string{"MARKER-SLICE"}, Reason: "MARKER-REASON",
	}
	row := RowFor(p, snapOf("node-2", "cpu", "std", "mem", "l", "st", "local"), end)
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "MARKER") || strings.Contains(s, "/home/") || strings.Contains(s, "/usr/") {
		t.Errorf("request content reached the ledger row: %s", s)
	}
}

func TestRowForDoesNotAliasInput(t *testing.T) {
	started := t0
	exit := 7
	p := placement(model.PlExited, &started)
	p.ExitCode = &exit
	row := RowFor(p, nil, end)
	*row.ExitCode = 99
	*row.StartedAt = end
	if exit != 7 || !started.Equal(t0) {
		t.Errorf("row aliases the placement: exit=%d started=%v", exit, started)
	}
}

func TestRate(t *testing.T) {
	s := func(v string) *string { return &v }
	tests := []struct {
		cpu, mem, gpu, host *string
		want                *float64
	}{
		{s("perf"), s("xl"), s("cuda:24"), nil, fp(1.20)},
		{s("perf"), s("xl"), s("cuda"), nil, fp(1.20)},
		{s("perf"), s("l"), s("cuda:15"), s("alwayson"), fp(1.20)},
		{s("perf"), s("l"), s("none"), nil, fp(0.45)},
		{s("std"), s("l"), s("none"), nil, fp(0.45)},
		{s("low"), s("m"), nil, nil, fp(0.75)},
		{s("low"), s("m"), nil, s("mobile"), fp(0.75)},
		{s("low"), s("m"), nil, s("alwayson"), fp(0.45)},
		{s("std"), s("m"), nil, nil, nil},
		{nil, nil, nil, nil, nil},
	}
	for _, tc := range tests {
		var got *float64
		if tc.host != nil {
			got = Rate(tc.cpu, tc.mem, tc.gpu, tc.host)
		} else {
			got = Rate(tc.cpu, tc.mem, tc.gpu)
		}
		if !approx(got, tc.want) {
			t.Errorf("Rate(%s,%s,%s,%s) = %v, want %v", str(tc.cpu), str(tc.mem), str(tc.gpu), str(tc.host), got, tc.want)
		}
	}
}
