package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func writePSI(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPsiSome(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, body string
		a10, a60   float64
		ok         bool
	}{
		{"both lines", "some avg10=66.63 avg60=68.40 avg300=54.70 total=58094346140\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n", 66.63, 68.40, true},
		{"full first", "full avg10=9.00 avg60=9.00 avg300=9.00 total=1\nsome avg10=1.50 avg60=2.50 avg300=3 total=2\n", 1.50, 2.50, true},
		{"no some line", "full avg10=1.00 avg60=1.00 avg300=1.00 total=1\n", 0, 0, false},
		{"avg60 missing", "some avg10=1.00 avg300=1.00 total=1\n", 0, 0, false},
		{"not a number", "some avg10=x avg60=1.00 avg300=1.00 total=1\n", 0, 0, false},
		{"out of range", "some avg10=101 avg60=1.00 avg300=1.00 total=1\n", 0, 0, false},
		{"negative", "some avg10=-1 avg60=1.00 avg300=1.00 total=1\n", 0, 0, false},
		{"empty", "", 0, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			writePSI(t, dir, "f", c.body)
			a10, a60, ok := psiSome(filepath.Join(dir, "f"))
			if ok != c.ok || (ok && (a10 != c.a10 || a60 != c.a60)) {
				t.Fatalf("psiSome = %v %v %v, want %v %v %v", a10, a60, ok, c.a10, c.a60, c.ok)
			}
		})
	}
	if _, _, ok := psiSome(filepath.Join(dir, "absent")); ok {
		t.Fatal("an unreadable file must not be ok")
	}
}

// TestHeartbeatPressure: the heartbeat carries what was read and nothing else.
// A missing file leaves its field nil (not 0); no readable file leaves the
// whole reading nil.
func TestHeartbeatPressure(t *testing.T) {
	a := newAgent(t, emptyUnitsRunner(), sampleReport())
	if err := os.WriteFile(a.LoadavgPath, []byte("3.5 1 1 1/2 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.PressureDir = t.TempDir()
	hb, err := a.TickHeartbeat(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hb.Pressure != nil {
		t.Fatalf("no PSI file readable, pressure = %+v, want nil", hb.Pressure)
	}
	writePSI(t, a.PressureDir, "cpu", "some avg10=12.50 avg60=30.25 avg300=1 total=1\n")
	writePSI(t, a.PressureDir, "io", "some avg10=0.75 avg60=0.10 avg300=1 total=1\nfull avg10=0 avg60=0 avg300=0 total=0\n")
	hb, err = a.TickHeartbeat(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := hb.Pressure
	if p == nil || p.CPUSomeAvg10 == nil || *p.CPUSomeAvg10 != 12.50 || p.CPUSomeAvg60 == nil || *p.CPUSomeAvg60 != 30.25 {
		t.Fatalf("cpu pressure = %+v", p)
	}
	if p.IOSomeAvg10 == nil || *p.IOSomeAvg10 != 0.75 {
		t.Fatalf("io pressure = %+v", p.IOSomeAvg10)
	}
	if p.MemSomeAvg10 != nil {
		t.Fatalf("memory file absent, mem = %v, want nil (never 0)", *p.MemSomeAvg10)
	}
}
