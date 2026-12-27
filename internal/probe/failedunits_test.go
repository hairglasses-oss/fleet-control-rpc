package probe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// unitSource answers systemctl list-units/show by scope; every other call fails.
type unitSource struct {
	FixtureSource
	list    map[string]string // scope flag -> list-units output
	show    map[string]string // scope flag -> show output
	listErr map[string]bool
	calls   []string
}

func (s *unitSource) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	s.calls = append(s.calls, name+" "+strings.Join(args, " "))
	if name != "systemctl" || len(args) < 2 {
		return nil, errors.New("unexpected command")
	}
	switch args[0] {
	case "list-units":
		if s.listErr[args[1]] {
			return nil, errors.New("Failed to connect to bus")
		}
		if out, ok := s.list[args[1]]; ok {
			return []byte(out), nil
		}
	case "show":
		if out, ok := s.show[args[1]]; ok {
			return []byte(out), nil
		}
	}
	return nil, errors.New("no fixture")
}

func TestCollectFailedUnits(t *testing.T) {
	now := time.Date(2026, 11, 13, 16, 30, 0, 0, time.UTC)
	src := &unitSource{
		list: map[string]string{
			"--user": "a.service loaded failed failed creating_session=x\n" +
				"fbf-studio-host-1.service loaded failed failed [systemd-run] /bin/x run --apply\n",
			"--system": "",
		},
		show: map[string]string{
			"--user": "Id=a.service\nActiveState=failed\nStateChangeTimestamp=Fri 2026-11-13 12:50:04 UTC\n\n" +
				"Id=fbf-studio-host-1.service\nActiveState=failed\nStateChangeTimestamp=\n",
		},
	}
	facts := map[string]string{}
	collectFailedUnits(context.Background(), src, now, facts)
	want := map[string]string{
		"units.failed.checked_at":   "2026-11-13T16:30:00Z",
		"units.failed.user.state":   "ok",
		"units.failed.user.count":   "2",
		"units.failed.user.00":      "a.service 2026-11-13T12:50:04Z",
		"units.failed.user.01":      "fbf-studio-host-1.service -",
		"units.failed.system.state": "ok",
		"units.failed.system.count": "0",
	}
	if len(facts) != len(want) {
		t.Errorf("facts = %v, want %v", facts, want)
	}
	for k, v := range want {
		if facts[k] != v {
			t.Errorf("%s = %q, want %q", k, facts[k], v)
		}
	}
	for _, c := range src.calls {
		if strings.HasPrefix(c, "systemctl show --system") {
			t.Errorf("show ran for an empty scope: %q", c)
		}
	}
}

func TestCollectFailedUnitsUnknown(t *testing.T) {
	now := time.Date(2026, 11, 13, 16, 30, 0, 0, time.UTC)
	cases := map[string]*unitSource{
		"bus error":     {listErr: map[string]bool{"--user": true}, list: map[string]string{"--system": ""}},
		"not a unit":    {list: map[string]string{"--user": "LoadState=not-found\n", "--system": ""}},
		"space in name": {list: map[string]string{"--user": "a b.service loaded failed failed\n", "--system": ""}},
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			facts := map[string]string{}
			collectFailedUnits(context.Background(), src, now, facts)
			if facts["units.failed.user.state"] != "unknown" {
				t.Fatalf("user.state = %q, want unknown", facts["units.failed.user.state"])
			}
			if _, ok := facts["units.failed.user.count"]; ok {
				t.Errorf("count published for an unknown scope")
			}
			if facts["units.failed.system.state"] != "ok" {
				t.Errorf("system scope affected: %q", facts["units.failed.system.state"])
			}
		})
	}
}

func TestCollectFailedUnitsCapAndShowMismatch(t *testing.T) {
	var list, show strings.Builder
	for i := 0; i < FailedUnitsCap+5; i++ {
		fmt.Fprintf(&list, "u%d.service loaded failed failed d\n", i)
	}
	// show answers for one listed unit as no longer failed, and for an unlisted one.
	show.WriteString("Id=u0.service\nActiveState=active\nStateChangeTimestamp=Fri 2026-11-13 12:50:04 UTC\n\n")
	show.WriteString("Id=zz.service\nActiveState=failed\nStateChangeTimestamp=Fri 2026-11-13 12:50:04 UTC\n\n")
	show.WriteString("Id=u1.service\nActiveState=failed\nStateChangeTimestamp=Fri 2026-11-13 12:50:04 PST\n")
	src := &unitSource{list: map[string]string{"--user": list.String(), "--system": ""}, show: map[string]string{"--user": show.String()}}
	facts := map[string]string{}
	collectFailedUnits(context.Background(), src, time.Now(), facts)
	if facts["units.failed.user.count"] != fmt.Sprint(FailedUnitsCap+5) {
		t.Errorf("count = %q", facts["units.failed.user.count"])
	}
	last := fmt.Sprintf("units.failed.user.%02d", FailedUnitsCap-1)
	if facts[last] == "" {
		t.Errorf("%s missing", last)
	}
	if v, ok := facts[fmt.Sprintf("units.failed.user.%02d", FailedUnitsCap)]; ok {
		t.Errorf("published past the cap: %q", v)
	}
	if facts["units.failed.user.00"] != "u0.service -" {
		t.Errorf("non-failed show row used: %q", facts["units.failed.user.00"])
	}
	if facts["units.failed.user.01"] != "u1.service -" {
		t.Errorf("non-UTC timestamp used: %q", facts["units.failed.user.01"])
	}
}

// TestCollectPublishesFailedUnits pins the wiring into Collect: an empty
// fixture host answers no systemctl, so both scopes read unknown.
func TestCollectPublishesFailedUnits(t *testing.T) {
	r := Collect(context.Background(), FixtureSource{Dir: t.TempDir()}, Options{Now: fixedNow, Hostname: "empty"})
	if r.Facts["units.failed.checked_at"] == "" || r.Facts["units.failed.user.state"] != "unknown" || r.Facts["units.failed.system.state"] != "unknown" {
		t.Fatalf("failed-unit facts missing from Collect: %v", r.Facts)
	}
}
