package probe

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const objMirrorJSON = `{"schema":"fleet.services.v1","services":{"garage":{"endpoints":[
 {"host":"studio-host","site":"node-1-site","serves_sites":["node-1-site"],"url":"https://studio-host.example.invalid:3900/ignored?x=1"},
 {"host":"studio-host-2","site":"alpha-site","serves_sites":["alpha-site"],"url":"https://studio-host-2.example.invalid:3900"}]}}}`

// objSrc is a fixture tree that records every command it is asked to run.
type objSrc struct {
	FixtureSource
	calls [][]string
}

func (s *objSrc) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	s.calls = append(s.calls, append([]string{name}, args...))
	return s.FixtureSource.Run(ctx, name, args...)
}

// objTree writes a host tree: a btrfs root, a hostname, a services mirror and a curl fixture.
// curl "" writes no fixture (the command fails as unscripted); "ERR" writes a .err file.
func objTree(t *testing.T, hostname, mirror, curl string) *objSrc {
	t.Helper()
	dir := t.TempDir()
	put := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("proc/mounts", "/dev/mapper/root / btrfs rw,noatime,subvol=/@ 0 0\n")
	put("etc/hostname", hostname+"\n")
	if mirror != "" {
		put("srv/services.json", mirror)
	}
	switch curl {
	case "":
	case "ERR":
		put("cmd/curl.err", "")
	default:
		put("cmd/curl.out", curl)
	}
	return &objSrc{FixtureSource: FixtureSource{Dir: dir}}
}

func objRun(src Source, o Options) (Label, map[string]string) {
	facts := map[string]string{}
	return collectStorage(context.Background(), src, o, facts, stNow), facts
}

func hasClass(l Label, c string) bool {
	return slices.Contains(strings.Split(l.Value, ","), c)
}

func TestObjEmittedWhenOwnEndpointAnswers(t *testing.T) {
	src := objTree(t, "studio-host", objMirrorJSON, "403")
	// The agent passes its hid (node-1) as Hostname; the endpoint row names the real hostname.
	l, facts := objRun(src, Options{Hostname: "node-1", ServicesPath: "/srv/services.json"})
	if l.State != StateObserved || !hasClass(l, "obj") || !hasClass(l, "home") {
		t.Fatalf("label %+v, want obj and home", l)
	}
	if facts["st.obj_state"] != "ok" || facts["st.obj_endpoint"] != "studio-host.example.invalid:3900" || facts["st.obj_http"] != "403" {
		t.Fatalf("facts %v", facts)
	}
	if l.Evidence["obj"] != "ok studio-host.example.invalid:3900" {
		t.Fatalf("evidence %v", l.Evidence)
	}
	want := []string{"curl", "-sS", "-o", "/dev/null", "-m", "3", "-w", "%{http_code}", "https://studio-host.example.invalid:3900/"}
	if len(src.calls) != 1 || !slices.Equal(src.calls[0], want) {
		t.Fatalf("ran %q, want one %q (no path, query or credential from the mirror)", src.calls, want)
	}
}

func TestObjWithheld(t *testing.T) {
	cases := []struct {
		name, host, mirror, curl, site string
		wantState                      string
		wantCurl                       bool
	}{
		{"request fails", "studio-host", objMirrorJSON, "ERR", "", "unreachable: request failed", true},
		{"no status", "studio-host", objMirrorJSON, "000", "", "unreachable: no http status", true},
		{"garbage status", "studio-host", objMirrorJSON, "<html>", "", "unreachable: no http status", true},
		{"server error", "studio-host", objMirrorJSON, "503", "", "unreachable: http 503", true},
		{"client host, no site", "studio-host-3", objMirrorJSON, "403", "", "site unknown: no endpoint on this host and no site match", false},
		{"client host, unknown site", "studio-host-3", objMirrorJSON, "403", "mars-site", "site unknown: no endpoint on this host and no site match", false},
		{"mirror missing", "studio-host", "", "403", "", "unknown: services mirror unreadable", false},
		{"mirror unparsable", "studio-host", "{not json", "403", "", "unknown: services mirror unparsable", false},
		{"no endpoints", "studio-host", `{"services":{"garage":{}}}`, "403", "", "no endpoint in the services mirror", false},
		{"plain http url", "h1", `{"services":{"garage":{"endpoints":[{"host":"h1","url":"http://h1:3900"}]}}}`, "200", "", "endpoint url rejected (want https, no userinfo)", false},
		{"userinfo url", "h1", `{"services":{"garage":{"endpoints":[{"host":"h1","url":"https://k:s@h1:3900"}]}}}`, "200", "", "endpoint url rejected (want https, no userinfo)", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := objTree(t, c.host, c.mirror, c.curl)
			l, facts := objRun(src, Options{ServicesPath: "/srv/services.json", Site: c.site})
			if l.State != StateObserved || hasClass(l, "obj") || !hasClass(l, "home") {
				t.Fatalf("label %+v: obj must be withheld and the mount classes kept", l)
			}
			if facts["st.obj_state"] != c.wantState || l.Evidence["obj"] != "withheld: "+c.wantState {
				t.Fatalf("state %q evidence %q, want %q", facts["st.obj_state"], l.Evidence["obj"], c.wantState)
			}
			if (len(src.calls) > 0) != c.wantCurl {
				t.Fatalf("curl calls %q, want run=%v", src.calls, c.wantCurl)
			}
		})
	}
}

func TestObjClientUsesItsSiteEndpoint(t *testing.T) {
	src := objTree(t, "studio-host-4", objMirrorJSON, "403")
	l, facts := objRun(src, Options{ServicesPath: "/srv/services.json", Site: "alpha-site"})
	if !hasClass(l, "obj") || facts["st.obj_endpoint"] != "studio-host-2.example.invalid:3900" {
		t.Fatalf("label %q facts %v", l.Value, facts)
	}
	// A host that runs an endpoint uses its own even when its site setting names another.
	src = objTree(t, "studio-host", objMirrorJSON, "403")
	if _, facts := objRun(src, Options{ServicesPath: "/srv/services.json", Site: "alpha-site"}); facts["st.obj_endpoint"] != "studio-host.example.invalid:3900" {
		t.Fatalf("own endpoint not preferred: %v", facts)
	}
}

func TestObjOffWithoutServicesPath(t *testing.T) {
	src := objTree(t, "studio-host", objMirrorJSON, "403")
	l, facts := objRun(src, Options{})
	if hasClass(l, "obj") || len(src.calls) != 0 {
		t.Fatalf("label %q calls %q", l.Value, src.calls)
	}
	for k := range facts {
		if strings.HasPrefix(k, "st.obj") {
			t.Fatalf("fact %s set with no services path", k)
		}
	}
	if _, set := l.Evidence["obj"]; set {
		t.Fatalf("evidence carries obj: %v", l.Evidence)
	}
}
