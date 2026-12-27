package relayrev

import (
	"errors"
	"strings"
	"testing"
)

func TestParseBuildInfo(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		rev     string
		mod     bool
		wantErr error
	}{
		{"valid", "# HELP fleet_mesh_build_info x\n# TYPE fleet_mesh_build_info gauge\nfleet_mesh_up 1\nfleet_mesh_build_info{revision=\"1833ada8abc\",modified=\"false\"} 1\n", "1833ada8abc", false, nil},
		{"modified true, label order swapped, spaces", "fleet_mesh_build_info{ modified=\"true\", revision=\"abc\" } 1\n", "abc", true, nil},
		{"unknown build", "fleet_mesh_build_info{revision=\"unknown\",modified=\"unknown\"} 1\n", "unknown", false, nil},
		{"crlf and garbage around", "\x00\x01 junk{{{\r\nfleet_mesh_build_info{revision=\"r1\",modified=\"false\"} 1\r\nnot a metric", "r1", false, nil},
		{"escaped quote parsed then refused by the charset", "fleet_mesh_build_info{revision=\"a\\\"b\",modified=\"false\"} 1\n", "", false, ErrNoRevision},
		{"escaped quote in another label kept", "fleet_mesh_build_info{note=\"a\\\"b\",revision=\"12345678\",modified=\"true\"} 1\n", "12345678", true, nil},
		{"first valid wins", "fleet_mesh_build_info{modified=\"false\"} 1\nfleet_mesh_build_info{revision=\"second\",modified=\"false\"} 1\n", "second", false, nil},
		{"missing metric", "fleet_mesh_up 1\nfleet_mesh_uptime_seconds 5\n", "", false, ErrNoBuildInfo},
		{"longer metric name is not it", "fleet_mesh_build_info_total{revision=\"x\"} 1\n", "", false, ErrNoBuildInfo},
		{"empty", "", "", false, ErrNoBuildInfo},
		{"no revision label", "fleet_mesh_build_info{modified=\"false\"} 1\n", "", false, ErrNoRevision},
		{"empty revision", "fleet_mesh_build_info{revision=\"\",modified=\"false\"} 1\n", "", false, ErrNoRevision},
		{"revision too long", "fleet_mesh_build_info{revision=\"" + strings.Repeat("a", 65) + "\",modified=\"false\"} 1\n", "", false, ErrNoRevision},
		{"revision with space", "fleet_mesh_build_info{revision=\"abc def\",modified=\"false\"} 1\n", "", false, ErrNoRevision},
		{"unterminated labels", "fleet_mesh_build_info{revision=\"abc\n", "", false, ErrNoRevision},
		{"garbage", "<html>502 Bad Gateway</html>\n\x7fELF\n", "", false, ErrNoBuildInfo},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rev, mod, err := ParseBuildInfo(strings.NewReader(c.in))
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			if rev != c.rev || mod != c.mod {
				t.Fatalf("got (%q,%v), want (%q,%v)", rev, mod, c.rev, c.mod)
			}
		})
	}
}
