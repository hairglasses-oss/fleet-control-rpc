package store

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const hotLine = "pid=2840113 start=2026-11-09T21:14:05Z cpu_pct=97 comm=bash argv0=bash etimes=187412 cgroup=/user.slice/user-1000.slice/session-3.scope sigcgt=0000000000010002"

func ip(n int) *int { return &n }

func TestParseHotProcTable(t *testing.T) {
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	codexLine := strings.Replace(hotLine, "comm=bash argv0=bash", "comm=codex argv0=codex", 1)
	dashLine := "pid=7 start=- cpu_pct=- comm=- argv0=- etimes=- cgroup=- sigcgt=-"
	bad := []string{
		"pid=1 start=2026-11-09T21:14:05Z cpu_pct=9 comm=x argv0=x etimes=1 cgroup=/a",            // missing sigcgt
		"pid=abc start=2026-11-09T21:14:05Z cpu_pct=9 comm=x argv0=x etimes=1 cgroup=/a sigcgt=0", // bad pid
		"pid=1 start=yesterday cpu_pct=9 comm=x argv0=x etimes=1 cgroup=/a sigcgt=0",              // bad start
		"pid=1 start=- cpu_pct=9 comm=x argv0=x etimes=1 cgroup=/a sigcgt=0 pid=2",                // duplicate key
		"pid=1 start=- cpu_pct=9 comm=x$(id) argv0=x etimes=1 cgroup=/a sigcgt=0",                 // charset
		"garbage", // no key=value
		"pid=1 start=- cpu_pct=-5 comm=x argv0=x etimes=1 cgroup=/a sigcgt=0", // negative cpu
		"pid=0 start=- cpu_pct=5 comm=x argv0=x etimes=1 cgroup=/a sigcgt=0",  // pid 0
		"pid=1 start=- cpu_pct=5 comm=x argv0=x etimes=-3 cgroup=/a sigcgt=0", // negative etimes
	}
	tests := []struct {
		name  string
		facts map[string]string
		want  *model.HotProc // ObservedAt is filled in below
	}{
		{"no state", map[string]string{"hotproc.count": "3"}, nil},
		{
			"observed zero",
			map[string]string{"hotproc.state": "observed", "hotproc.count": "0", "hotproc.closing_scope_count": "0"},
			&model.HotProc{State: "observed", Count: ip(0), ClosingScopeCount: ip(0), Top: []model.HotProcEntry{}},
		},
		{
			"observed zero ignores top",
			map[string]string{"hotproc.state": "observed", "hotproc.count": "0", "hotproc.top": hotLine},
			&model.HotProc{State: "observed", Count: ip(0), Top: []model.HotProcEntry{}},
		},
		{
			"closing missing is null",
			map[string]string{"hotproc.state": "observed", "hotproc.count": "1", "hotproc.top": hotLine},
			&model.HotProc{State: "observed", Count: ip(1), Top: nil},
		}, // Top checked separately
		{
			"error with reason",
			map[string]string{"hotproc.state": "error", "hotproc.reason": "pid_limit", "hotproc.count": "9"},
			&model.HotProc{State: "error", Reason: "pid_limit"},
		},
		{"error no reason", map[string]string{"hotproc.state": "error"}, &model.HotProc{State: "error", Reason: "unspecified"}},
		{"error bad reason", map[string]string{"hotproc.state": "error", "hotproc.reason": "a b;c"}, &model.HotProc{State: "error", Reason: "invalid_reason"}},
		{"unknown state", map[string]string{"hotproc.state": "fine"}, &model.HotProc{State: "error", Reason: "invalid_state"}},
		{"bad count", map[string]string{"hotproc.state": "observed", "hotproc.count": "-1"}, &model.HotProc{State: "error", Reason: "invalid_count"}},
		{"missing count", map[string]string{"hotproc.state": "observed"}, &model.HotProc{State: "error", Reason: "invalid_count"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseHotProc(tc.facts, now)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("got %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatal("got nil")
			}
			tc.want.ObservedAt = now
			if tc.name == "closing missing is null" {
				if len(got.Top) != 1 || got.Top[0].Pid != 2840113 {
					t.Fatalf("top %+v", got.Top)
				}
				got.Top = nil
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}

	t.Run("real-format entry", func(t *testing.T) {
		got := parseHotProc(map[string]string{"hotproc.state": "observed", "hotproc.count": "36", "hotproc.closing_scope_count": "34", "hotproc.top": hotLine + ";" + codexLine}, now)
		if got.Count == nil || *got.Count != 36 || got.ClosingScopeCount == nil || *got.ClosingScopeCount != 34 || len(got.Top) != 2 || got.TopUnparsed != 0 {
			t.Fatalf("got %+v", got)
		}
		e := got.Top[0]
		if e.Pid != 2840113 || *e.CPUPct != 97 || *e.Comm != "bash" || *e.Argv0 != "bash" || *e.Etimes != 187412 ||
			*e.Cgroup != "/user.slice/user-1000.slice/session-3.scope" || *e.Sigcgt != "0000000000010002" ||
			!e.Start.Equal(time.Date(2026, 11, 9, 21, 14, 5, 0, time.UTC)) {
			t.Errorf("entry %+v", e)
		}
		if *got.Top[1].Comm != "codex" {
			t.Errorf("second entry %+v", got.Top[1])
		}
	})
	t.Run("dash values are null", func(t *testing.T) {
		got := parseHotProc(map[string]string{"hotproc.state": "observed", "hotproc.count": "1", "hotproc.top": dashLine}, now)
		if len(got.Top) != 1 {
			t.Fatalf("got %+v", got)
		}
		e := got.Top[0]
		if e.Pid != 7 || e.Start != nil || e.CPUPct != nil || e.Comm != nil || e.Argv0 != nil || e.Etimes != nil || e.Cgroup != nil || e.Sigcgt != nil {
			t.Errorf("entry %+v", e)
		}
		b, _ := json.Marshal(e)
		if !strings.Contains(string(b), `"cpu_pct":null`) || !strings.Contains(string(b), `"comm":null`) {
			t.Errorf("json %s", b)
		}
	})
	t.Run("malformed entry skipped and counted", func(t *testing.T) {
		top := strings.Join(append(bad, hotLine), ";")
		got := parseHotProc(map[string]string{"hotproc.state": "observed", "hotproc.count": "12", "hotproc.top": top}, now)
		if got.State != "observed" || len(got.Top) != 1 || got.Top[0].Pid != 2840113 || got.TopUnparsed != len(bad) {
			t.Fatalf("state=%s top=%d unparsed=%d (want %d)", got.State, len(got.Top), got.TopUnparsed, len(bad))
		}
	})
	t.Run("top capped at five", func(t *testing.T) {
		line := strings.Repeat(hotLine+";", 7)
		got := parseHotProc(map[string]string{"hotproc.state": "observed", "hotproc.count": "9", "hotproc.top": line}, now)
		if len(got.Top) != model.MaxHotProcTop {
			t.Errorf("top %d entries, want %d", len(got.Top), model.MaxHotProcTop)
		}
	})
}

// TestHotProcReplacedNotMerged: a later report without hotproc.state clears the
// stored group (absent), and a report with one replaces it.
func TestHotProcReplacedNotMerged(t *testing.T) {
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	prev := model.HostFacts{Compositor: "niri"}
	f := map[string]string{"hotproc.state": "observed", "hotproc.count": "1", "hotproc.top": hotLine}
	a := parseHostFacts(prev, f, now)
	if a.HotProc == nil || a.Compositor != "niri" {
		t.Fatalf("a = %+v", a)
	}
	b := parseHostFacts(a, map[string]string{"compositor": "niri"}, now.Add(time.Minute))
	if b.HotProc != nil {
		t.Fatalf("hotproc survived a report with no hotproc.state: %+v", b.HotProc)
	}
}

// TestHotProcStoreRoundTrip: through ApplyHostReport and HostFacts on a real store.
func TestHotProcStoreRoundTrip(t *testing.T) {
	s := newStore(t)
	ensure(t, s, "node-1")
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	applyFacts(t, s, "node-1", map[string]string{"hotproc.state": "observed", "hotproc.count": "1", "hotproc.top": hotLine}, now)
	f, err := s.HostFacts(ctx, "node-1")
	if err != nil || f.HotProc == nil || f.HotProc.Count == nil || *f.HotProc.Count != 1 || len(f.HotProc.Top) != 1 || !f.HotProc.ObservedAt.Equal(now) {
		t.Fatalf("facts %+v err %v", f.HotProc, err)
	}
	applyFacts(t, s, "node-1", map[string]string{"compositor": "niri"}, now.Add(time.Minute))
	f, _ = s.HostFacts(ctx, "node-1")
	if f.HotProc != nil {
		t.Errorf("hotproc not cleared: %+v", f.HotProc)
	}
}

// TestParseHotProcYoung: the short window is parsed beside count; an
// absent or invalid young_count stays nil (never 0), bad young entries are
// counted, the cap applies, and an error state carries no young window.
func TestParseHotProcYoung(t *testing.T) {
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	codexLine := strings.Replace(hotLine, "comm=bash argv0=bash", "comm=codex argv0=codex", 1)
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{"hotproc.state": "observed", "hotproc.count": "0"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	got := parseHotProc(base(map[string]string{"hotproc.young_count": "3", "hotproc.young_top": codexLine + ";garbage"}), now)
	if got.YoungCount == nil || *got.YoungCount != 3 || len(got.YoungTop) != 1 || got.YoungTopUnparsed != 1 || *got.YoungTop[0].Comm != "codex" {
		t.Fatalf("young: %+v", got)
	}
	if got.Count == nil || *got.Count != 0 || len(got.Top) != 0 {
		t.Fatalf("count side changed: %+v", got)
	}
	for _, v := range []string{"", "-1", "x", "07", "99999999999"} {
		m := base(map[string]string{"hotproc.young_top": codexLine})
		if v != "" {
			m["hotproc.young_count"] = v
		}
		if g := parseHotProc(m, now); g.YoungCount != nil || g.YoungTop != nil {
			t.Errorf("young_count %q: %+v", v, g)
		}
	}
	z := parseHotProc(base(map[string]string{"hotproc.young_count": "0", "hotproc.young_top": codexLine}), now)
	if z.YoungCount == nil || *z.YoungCount != 0 || z.YoungTop == nil || len(z.YoungTop) != 0 {
		t.Fatalf("young zero: %+v", z)
	}
	many := strings.TrimSuffix(strings.Repeat(codexLine+";", 9), ";")
	c := parseHotProc(base(map[string]string{"hotproc.young_count": "9", "hotproc.young_top": many}), now)
	if len(c.YoungTop) != model.MaxHotProcTop {
		t.Fatalf("young cap: %d", len(c.YoungTop))
	}
	e := parseHotProc(map[string]string{"hotproc.state": "error", "hotproc.reason": "deadline", "hotproc.young_count": "2"}, now)
	if e.YoungCount != nil {
		t.Fatalf("error state with a young window: %+v", e)
	}
	// Round trip through the stored JSON keeps the window.
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var back model.HotProc
	if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(&back, got) {
		t.Fatalf("round trip: %v %+v", err, back)
	}
}
