package hostfence

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setup(t *testing.T, inline, file string) {
	t.Helper()
	t.Setenv(EnvPrefixes, inline)
	t.Setenv(EnvPrefixesFile, file)
	Reload()
	t.Cleanup(Reload)
}

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "prefixes.txt")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func has(list []string, want string) bool {
	for _, p := range list {
		if p == want {
			return true
		}
	}
	return false
}

func TestBuiltinOnlyWhenUnconfigured(t *testing.T) {
	setup(t, "", "")
	got, err := Prefixes()
	if err != nil {
		t.Fatal(err)
	}
	if Configured() {
		t.Fatal("Configured() true with no configuration")
	}
	if len(got) != len(Builtin()) {
		t.Fatalf("got %v, want exactly the built-in list %v", got, Builtin())
	}
	for _, p := range Builtin() {
		if !has(got, p) {
			t.Fatalf("built-in prefix %q missing from %v", p, got)
		}
	}
}

func TestBuiltinSetPinned(t *testing.T) {
	want := "fenced-host,finance-pc,home-pc,laptop-1,laptop-2,node-7,node-8,restricted-u1,restricted-u2,teammate-host"
	setup(t, "", "")
	got, _ := Prefixes()
	if strings.Join(got, ",") != want {
		t.Fatalf("built-in exclusion set changed: %v", got)
	}
}

func TestInlineAndFileMergeWithBuiltin(t *testing.T) {
	f := writeFile(t, "# deployment list\next-two  # trailing note\n\n  EXT-Three\next-one\n# end\n")
	setup(t, " ext-one, ext-four\next-five ", f)
	got, err := Prefixes()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range append(Builtin(), "ext-one", "ext-two", "ext-three", "ext-four", "ext-five") {
		if !has(got, want) {
			t.Fatalf("%q missing from %v", want, got)
		}
	}
	if len(got) != len(Builtin())+5 {
		t.Fatalf("duplicate not collapsed: %v", got)
	}
	if !Configured() {
		t.Fatal("Configured() false")
	}
}

func TestBadConfigurationReturnsError(t *testing.T) {
	big := strings.Repeat("ext-a\n", 20000)
	cases := []struct {
		name         string
		inline, file string
		bodyFile     *string
	}{
		{name: "separators only", inline: " , ,\n"},
		{name: "inline has glob", inline: "ext-*"},
		{name: "inline has slash", inline: "ext/one"},
		{name: "inline too long", inline: strings.Repeat("a", 64)},
		{name: "inline leading dash", inline: "-ext"},
		{name: "file missing", file: filepath.Join(t.TempDir(), "absent")},
		{name: "file is a directory", file: t.TempDir()},
		{name: "file empty", bodyFile: ptr("")},
		{name: "file comments only", bodyFile: ptr("# nothing\n\n   # more\n")},
		{name: "file garbage", bodyFile: ptr("ext-ok\n{\"json\": true}\n")},
		{name: "file binary", bodyFile: ptr("ext\x00one\n")},
		{name: "file too large", bodyFile: &big},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			file := c.file
			if c.bodyFile != nil {
				file = writeFile(t, *c.bodyFile)
			}
			setup(t, c.inline, file)
			got, err := Prefixes()
			if err == nil {
				t.Fatalf("no error; prefixes %v", got)
			}
			if Validate() == nil {
				t.Fatal("Validate returned nil for a bad configuration")
			}
			for _, p := range Builtin() {
				if !has(got, p) {
					t.Fatalf("built-in %q dropped on error", p)
				}
			}
		})
	}
}

func TestFileEndMarker(t *testing.T) {
	cases := []struct {
		name, body, wantErr string
		want                []string
	}{
		{name: "cut at a line boundary", body: "ext-one\next-two\n", wantErr: "closing line"},
		{name: "cut inside a line", body: "ext-one\next-tw", wantErr: "newline"},
		{name: "marker cut inside its line", body: "ext-one\n# en", wantErr: "newline"},
		{name: "marker without final newline", body: "ext-one\n# end", wantErr: "newline"},
		{name: "marker followed by entries", body: "ext-one\n# end\next-two\n", wantErr: "closing line"},
		{name: "marker only", body: "# end\n", wantErr: "holds no prefix"},
		{name: "marker in wrong case", body: "ext-one\n# END\n", wantErr: "closing line"},
		{name: "marker with extra text", body: "ext-one\n# end of list\n", wantErr: "closing line"},
		{name: "marker only inside an entry line", body: "ext-one # end\n", wantErr: "closing line"},
		{name: "crlf with marker", body: "ext-one\r\next-two\r\n# end\r\n", want: []string{"ext-one", "ext-two"}},
		{name: "byte order mark", body: "\ufeffext-one\n# end\n", want: []string{"ext-one"}},
		{name: "byte order mark and crlf", body: "\ufeff# list\r\next-one\r\n# end\r\n", want: []string{"ext-one"}},
		{name: "blank lines around marker", body: "ext-one\n\n  # end  \n\n\n", want: []string{"ext-one"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setup(t, "", writeFile(t, c.body))
			got, err := Prefixes()
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want one containing %q (prefixes %v)", err, c.wantErr, got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range c.want {
				if !has(got, w) {
					t.Fatalf("%q missing from %v", w, got)
				}
			}
		})
	}
}

func TestErrorDoesNotEchoEntry(t *testing.T) {
	setup(t, "Secret_Name!", "")
	_, err := Prefixes()
	if err == nil || strings.Contains(strings.ToLower(err.Error()), "secret") {
		t.Fatalf("error must exist and must not echo the entry: %v", err)
	}
}

func TestReloadPicksUpChange(t *testing.T) {
	setup(t, "ext-one", "")
	if got, _ := Prefixes(); !has(got, "ext-one") {
		t.Fatal("ext-one missing")
	}
	t.Setenv(EnvPrefixes, "ext-two")
	if got, _ := Prefixes(); !has(got, "ext-one") {
		t.Fatal("cache should hold until Reload")
	}
	Reload()
	if got, _ := Prefixes(); has(got, "ext-one") || !has(got, "ext-two") {
		t.Fatalf("Reload did not apply: %v", got)
	}
}

func ptr(s string) *string { return &s }
