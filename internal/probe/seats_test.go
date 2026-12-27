package probe

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func meminfo(kb int64) string {
	return fmt.Sprintf("MemTotal:       999999999 kB\nMemFree:        1 kB\nMemAvailable:   %d kB\nBuffers:        1 kB\n", kb)
}

func TestSeatsNode1Fixture(t *testing.T) {
	s := collectSeats(context.Background(), FixtureSource{Dir: filepath.Join("testdata", "host-node-1-like")}, DefaultSeatBytes)
	// The fixture file holds MemAvailable 67108864 kB (64 GiB): 5 by memory, 16 by cpu.
	if s.State != StateObserved || s.Count != 5 {
		t.Fatalf("want observed count 5, got %+v", s)
	}
	if s.MemAvailableB != 67108864*1024 || s.NProc != 32 || s.SeatBytes != DefaultSeatBytes {
		t.Errorf("inputs wrong: %+v", s)
	}
	if !strings.Contains(s.Rule, "not measured") || !strings.Contains(s.Rule, "nproc/2") {
		t.Errorf("rule string: %q", s.Rule)
	}
}

func TestSeatsTable(t *testing.T) {
	cases := []struct {
		name      string
		meminfo   string // empty = file absent
		online    string // empty = file absent
		cpuinfo   string
		seatBytes int64
		wantState string
		wantCount int
		wantN     int
		reason    string
	}{
		{"node-1 numbers from brief", meminfo(78202336), "0-31\n", "", DefaultSeatBytes, StateObserved, 6, 32, ""},
		{"tiny memavailable", meminfo(1000), "0-31\n", "", DefaultSeatBytes, StateObserved, 0, 32, ""},
		{"cpu bound 8 cpus 200GiB", meminfo(200 * 1024 * 1024), "0-7\n", "", DefaultSeatBytes, StateObserved, 4, 8, ""},
		{"exact one seat memory boundary", meminfo(12 * 1024 * 1024), "0-31\n", "", DefaultSeatBytes, StateObserved, 1, 32, ""},
		{"one byte short of one seat", meminfo(12*1024*1024 - 1), "0-31\n", "", DefaultSeatBytes, StateObserved, 0, 32, ""},
		{"odd cpu count floors", meminfo(200 * 1024 * 1024), "0-6\n", "", DefaultSeatBytes, StateObserved, 3, 7, ""},
		{"single cpu zero seats", meminfo(200 * 1024 * 1024), "0\n", "", DefaultSeatBytes, StateObserved, 0, 1, ""},
		{"multi range", meminfo(200 * 1024 * 1024), "0-3,8-11\n", "", DefaultSeatBytes, StateObserved, 4, 8, ""},
		{"custom seat size", meminfo(10 * 1024 * 1024), "0-31\n", "", 2 * gib, StateObserved, 5, 32, ""},
		{"cpuinfo fallback when online missing", meminfo(200 * 1024 * 1024), "", "processor\t: 0\nmodel name\t: x\n\nprocessor\t: 1\n\nprocessor\t: 2\n\nprocessor\t: 3\n", DefaultSeatBytes, StateObserved, 2, 4, ""},
		{"cpuinfo fallback when online malformed", meminfo(200 * 1024 * 1024), "garbage\n", "processor : 0\nprocessor : 1\n", DefaultSeatBytes, StateObserved, 1, 2, ""},
		{"missing meminfo", "", "0-31\n", "", DefaultSeatBytes, StateUnknown, 0, 0, "MemAvailable"},
		{"meminfo without MemAvailable", "MemTotal: 1 kB\n", "0-31\n", "", DefaultSeatBytes, StateUnknown, 0, 0, "no MemAvailable"},
		{"malformed MemAvailable value", "MemAvailable: lots kB\n", "0-31\n", "", DefaultSeatBytes, StateUnknown, 0, 0, "malformed"},
		{"MemAvailable missing unit", "MemAvailable: 100\n", "0-31\n", "", DefaultSeatBytes, StateUnknown, 0, 0, "malformed"},
		{"MemAvailable negative", "MemAvailable: -5 kB\n", "0-31\n", "", DefaultSeatBytes, StateUnknown, 0, 0, "malformed"},
		{"no cpu evidence at all", meminfo(200 * 1024 * 1024), "", "", DefaultSeatBytes, StateUnknown, 0, 0, "nproc"},
		{"online malformed and cpuinfo empty", meminfo(200 * 1024 * 1024), "7-3\n", "model name : x\n", DefaultSeatBytes, StateUnknown, 0, 0, "nproc"},
		{"zero seat size", meminfo(200 * 1024 * 1024), "0-31\n", "", 0, StateUnknown, 0, 0, "seat size"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			if c.meminfo != "" {
				mustWrite(t, filepath.Join(root, "proc/meminfo"), c.meminfo)
			}
			if c.online != "" {
				mustWrite(t, filepath.Join(root, "sys/devices/system/cpu/online"), c.online)
			}
			if c.cpuinfo != "" {
				mustWrite(t, filepath.Join(root, "proc/cpuinfo"), c.cpuinfo)
			}
			s := collectSeats(context.Background(), FixtureSource{Dir: root}, c.seatBytes)
			if s.State != c.wantState || s.Count != c.wantCount {
				t.Fatalf("got %+v, want state %s count %d", s, c.wantState, c.wantCount)
			}
			if c.wantState == StateObserved {
				if s.NProc != c.wantN || s.Reason != "" || s.SeatBytes != c.seatBytes || s.MemAvailableB == 0 {
					t.Errorf("observed fields wrong: %+v", s)
				}
			} else {
				if s.Reason == "" || !strings.Contains(s.Reason, c.reason) {
					t.Errorf("reason %q lacks %q", s.Reason, c.reason)
				}
				if s.MemAvailableB != 0 || s.NProc != 0 {
					t.Errorf("unknown must not report inputs: %+v", s)
				}
			}
		})
	}
}

func TestSeatsEmptyTree(t *testing.T) {
	s := collectSeats(context.Background(), FixtureSource{Dir: t.TempDir()}, DefaultSeatBytes)
	if s.State != StateUnknown || s.Count != 0 || s.Reason == "" {
		t.Fatalf("empty tree: %+v", s)
	}
}

func TestParseCPURanges(t *testing.T) {
	for in, want := range map[string]int{"0": 1, "0-31": 32, "0-3,8-11": 8, "0,2,4": 3, "0-0": 1} {
		got, err := parseCPURanges(in)
		if err != nil || got != want {
			t.Errorf("%q: got %d err %v want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "a", "3-1", "0-", "-3", "0,,2", "0-3,x"} {
		if _, err := parseCPURanges(in); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}

func TestSliceMemoryCannotInflateSeats(t *testing.T) {
	for _, current := range []string{"128849018880", "9223372036854775807"} {
		root := t.TempDir()
		mustWrite(t, filepath.Join(root, "proc/meminfo"), meminfo(12*1024*1024))
		mustWrite(t, filepath.Join(root, "sys/devices/system/cpu/online"), "0-31")
		mustWrite(t, filepath.Join(root, "sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service/agent.slice/memory.current"), current)
		s := collectSeats(context.Background(), FixtureSource{Dir: root}, DefaultSeatBytes)
		if s.State != StateObserved || s.Count != 1 {
			t.Fatalf("slice usage inflated available seats: %+v", s)
		}
		if !strings.Contains(s.Rule, "MemAvailable/") {
			t.Fatalf("misleading rule: %s", s.Rule)
		}
	}
}
