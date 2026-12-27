package accounting

import (
	"strings"
	"testing"
)

func TestValidateGateRequest(t *testing.T) {
	sha := strings.Repeat("ab", 20)
	ok := [][2]string{{"", ""}, {"/srv/example/repo", sha}}
	for _, c := range ok {
		if err := ValidateGateRequest(c[0], c[1]); err != nil {
			t.Errorf("%q %q: %v", c[0], c[1], err)
		}
	}
	bad := [][2]string{
		{"/srv/example/repo", ""},
		{"", sha},
		{"/srv/example/repo", sha[:12]},
		{"/srv/example/repo", strings.ToUpper(sha)},
		{"repo", sha},
		{"/srv/example/../etc", sha},
		{"/srv/example/repo/", sha},
		{"/var/lib/fleet/re\npo", sha},
		{"/" + strings.Repeat("a", MaxGateRepoLen), sha},
	}
	for _, c := range bad {
		if err := ValidateGateRequest(c[0], c[1]); err == nil {
			t.Errorf("%q %q: accepted", c[0], c[1])
		}
	}
}

func TestGateBlockValidate(t *testing.T) {
	sha := strings.Repeat("0f", 20)
	good := &Gate{Repo: "/r", Head: sha, Log: "/s/gate-logs/p.log"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, g := range []*Gate{
		{Repo: "", Head: "", Log: "/s/x.log"},
		{Repo: "/r", Head: sha, Log: "relative.log"},
		{Repo: "/r", Head: sha, Log: "/s/gate-logs/p.txt"},
	} {
		if g.Validate() == nil {
			t.Errorf("%+v accepted", g)
		}
	}
}
