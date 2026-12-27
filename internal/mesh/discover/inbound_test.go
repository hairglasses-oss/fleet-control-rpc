package discover

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	jAccept = `{"crossSessionInbound":"accept"}`
	jHold   = `{"crossSessionInbound":"hold"}`
	jRefuse = `{"crossSessionInbound":"refuse"}`
	jBogus  = `{"crossSessionInbound":"maybe"}`
	jNumber = `{"crossSessionInbound":7}`
	jNoKey  = `{"env":{"SOME_TOKEN":"sekrit-value"},"model":"x"}`
	jBroken = `{"crossSessionInbound":`
)

func TestDeriveInbound(t *testing.T) {
	type tc struct {
		name                                 string
		managed, user, project, local, flagf string // file bodies; "" = no file
		argv                                 []string
		noProc                               bool
		want, src, reasonHas                 string
	}
	cases := []tc{
		{name: "user accept", user: jAccept, want: "accept", src: "user"},
		{name: "managed outranks user", managed: jRefuse, user: jAccept, want: "refuse", src: "managed"},
		{name: "first trusted value wins even when looser", managed: jAccept, user: jRefuse, want: "accept", src: "managed"},
		{name: "inline flag outranks user", user: jAccept, argv: []string{"--settings", jHold}, want: "hold", src: "flag"},
		{name: "flag equals form", user: jRefuse, argv: []string{"--settings=" + jAccept}, want: "accept", src: "flag"},
		{name: "flag file", user: jAccept, flagf: jRefuse, argv: []string{"--settings", "FLAGFILE"}, want: "refuse", src: "flag"},
		{name: "relative flag file resolves from the process cwd", flagf: jHold, argv: []string{"--settings", "REL"}, want: "hold", src: "flag"},
		{name: "last flag wins", argv: []string{"--settings", jAccept, "--settings", jRefuse}, want: "refuse", src: "flag"},
		{name: "flag after -- is not read", user: jAccept, argv: []string{"--", "--settings", jRefuse}, want: "accept", src: "user"},
		{name: "flag without the key falls to user", user: jHold, argv: []string{"--settings", jNoKey}, want: "hold", src: "user"},
		{name: "stricter project applies", user: jAccept, project: jHold, want: "hold", src: "project"},
		{name: "looser project ignored", user: jHold, project: jAccept, want: "hold", src: "user"},
		{name: "local refuse over project hold", user: jAccept, project: jHold, local: jRefuse, want: "refuse", src: "local"},
		{name: "local refuse with no trusted value", local: jRefuse, want: "refuse", src: "local"},
		{name: "project accept alone does not apply", project: jAccept, want: "unknown", reasonHas: "no value"},
		{name: "nothing set", user: jNoKey, want: "unknown", reasonHas: "permission modes"},
		{name: "no files at all", want: "unknown", reasonHas: "no value"},
		{name: "unrecognized user value holds over managed accept", managed: jAccept, user: jBogus, want: "hold", src: "user", reasonHas: "unrecognized"},
		{name: "non-string user value holds", user: jNumber, want: "hold", src: "user", reasonHas: "not a string"},
		{name: "unrecognized managed value refuses", managed: jBogus, user: jAccept, want: "refuse", src: "managed"},
		{name: "refuse elsewhere beats an unrecognized project value", user: jRefuse, project: jBogus, want: "refuse", src: "user"},
		{name: "unrecognized flag value holds", user: jAccept, argv: []string{"--settings", jBogus}, want: "hold", src: "flag"},
		{name: "unparsable user file", user: jBroken, want: "unknown", reasonHas: "cannot read user"},
		{name: "unparsable managed hides a user refuse", managed: jBroken, user: jRefuse, want: "unknown", reasonHas: "cannot read managed"},
		{name: "managed refuse stands over an unparsable user file", managed: jRefuse, user: jBroken, want: "refuse", src: "managed"},
		{name: "local refuse stands over an unparsable user file", user: jBroken, local: jRefuse, want: "refuse", src: "local"},
		{name: "accept does not stand over an unparsable project file", user: jAccept, project: jBroken, want: "unknown", reasonHas: "cannot read project"},
		{name: "no cmdline hides a user value", user: jAccept, noProc: true, want: "unknown", reasonHas: "cannot read flag"},
		{name: "managed refuse stands with no cmdline", managed: jRefuse, noProc: true, want: "refuse", src: "managed"},
		{name: "flag file gone", user: jAccept, argv: []string{"--settings", "GONE"}, want: "unknown", reasonHas: "no longer exists"},
		{name: "flag with no value", user: jAccept, argv: []string{"--settings"}, want: "unknown", reasonHas: "without a value"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			cwd := filepath.Join(dir, "proj")
			must(t, os.MkdirAll(filepath.Join(cwd, ".claude"), 0o755))
			put := func(path, body string) string {
				if body != "" {
					must(t, os.WriteFile(path, []byte(body), 0o600))
				}
				return path
			}
			o := InboundOptions{
				ManagedSettings: put(filepath.Join(dir, "managed.json"), c.managed),
				UserSettings:    put(filepath.Join(dir, "user.json"), c.user),
			}
			put(filepath.Join(cwd, ".claude", "settings.json"), c.project)
			put(filepath.Join(cwd, ".claude", "settings.local.json"), c.local)
			flagAbs := put(filepath.Join(dir, "flag.json"), c.flagf)
			put(filepath.Join(cwd, "rel.json"), c.flagf)
			fp := newFakeProc(t)
			o.Proc = Proc{Root: fp.root}
			if !c.noProc {
				argv := []string{"claude"}
				for _, a := range c.argv {
					switch a {
					case "FLAGFILE":
						a = flagAbs
					case "REL":
						a = "rel.json"
					case "GONE":
						a = filepath.Join(dir, "gone.json")
					}
					argv = append(argv, a)
				}
				fp.add(100, 1, "claude", "111", cwd, argv...)
			}
			got := DeriveInbound(o, 100, cwd)
			if got.Value != c.want || got.Source != c.src {
				t.Fatalf("got %+v, want value %q source %q", got, c.want, c.src)
			}
			if c.reasonHas != "" && !strings.Contains(got.Reason, c.reasonHas) {
				t.Fatalf("reason %q lacks %q", got.Reason, c.reasonHas)
			}
			if got.Reason == "" {
				t.Fatalf("empty reason: %+v", got)
			}
			if strings.Contains(got.Reason, "sekrit") || strings.Contains(got.Reason, dir) {
				t.Fatalf("reason carries a value or a path: %q", got.Reason)
			}
		})
	}
}

func TestDeriveInboundUnreadableFileIsNotAbsent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	dir := t.TempDir()
	user := filepath.Join(dir, "user.json")
	must(t, os.WriteFile(user, []byte(jRefuse), 0o000))
	fp := newFakeProc(t)
	fp.add(100, 1, "claude", "111", "", "claude")
	got := DeriveInbound(InboundOptions{ManagedSettings: filepath.Join(dir, "none.json"), UserSettings: user, Proc: Proc{Root: fp.root}}, 100, "")
	if got.Value != InboundUnknown || !strings.Contains(got.Reason, "permission denied") {
		t.Fatalf("%+v", got)
	}
}

// The scan publishes the derived value per session: two sessions on one host
// differ when one was started with its own --settings.
func TestClaudeRowsCarryInbound(t *testing.T) {
	fp := newFakeProc(t)
	home := t.TempDir()
	reg := filepath.Join(home, "sessions")
	must(t, os.MkdirAll(reg, 0o755))
	must(t, os.WriteFile(filepath.Join(home, "settings.json"), []byte(jAccept), 0o600))
	fp.add(100, 1, "claude", "111", "", "claude")
	fp.add(101, 1, "claude", "112", "", "claude", "--settings", jRefuse)
	writeRegistry(t, reg, 100, map[string]any{"sessionId": "sid-100", "name": "a", "procStart": "111"})
	writeRegistry(t, reg, 101, map[string]any{"sessionId": "sid-101", "name": "b", "procStart": "112"})
	live, _, err := Claude(ClaudeOptions{RegistryDir: reg, Proc: Proc{Root: fp.root}, ManagedSettings: filepath.Join(home, "no-managed.json")}, time.Now())
	must(t, err)
	if len(live) != 2 {
		t.Fatalf("rows %d", len(live))
	}
	if live[0].Inbound != "accept" || live[0].InboundSource != "user" {
		t.Fatalf("row 0 %+v", live[0].Session)
	}
	if live[1].Inbound != "refuse" || live[1].InboundSource != "flag" {
		t.Fatalf("row 1 %+v", live[1].Session)
	}
}

func TestCodexRowsSayNoInboundControl(t *testing.T) {
	fp := newFakeProc(t)
	fp.add(300, 1, "codex", "9", "/w", "codex")
	empty := ""
	rep, _ := Run(context.Background(), Options{Host: "h", RegistryDir: t.TempDir(), ProcRoot: fp.root, TmuxPanes: &empty})
	if len(rep.Sessions) != 1 || rep.Sessions[0].Tool != ToolCodex {
		t.Fatalf("%+v", rep.Sessions)
	}
	if s := rep.Sessions[0]; s.Inbound != InboundUnknown || s.InboundReason != ReasonCodexNoInbound || s.InboundSource != "" {
		t.Fatalf("%+v", s)
	}
}
