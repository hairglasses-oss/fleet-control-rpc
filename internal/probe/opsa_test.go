package probe

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// opsaHost builds a home with a token file and a bin dir with op-sa and op.
func opsaHost(t *testing.T) (home, bin string) {
	t.Helper()
	root := t.TempDir()
	home = filepath.Join(root, "home")
	bin = filepath.Join(root, "bin")
	for _, d := range []string{filepath.Join(home, ".config", "op"), bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range []string{OpSABin, OpBin} {
		if err := os.WriteFile(filepath.Join(bin, b), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Placeholder bytes only: the rule never opens the file, so its content
	// is irrelevant beyond being non-empty.
	if err := os.WriteFile(OpSATokenPath(home), []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, bin
}

// statOnly is a Source with Stat but no Lstat.
type statOnly struct{ RealSource }

func (s statOnly) Lstat() {}

func TestOpSAStatus(t *testing.T) {
	uid := os.Getuid()
	src := RealSource{Root: "/"}
	type tc struct {
		name         string
		mut          func(home, bin string)
		uid          int
		home         string // overrides when set to "-" (empty) or a relative path
		src          Source
		ready, why   string
		wantBinFound bool
	}
	cases := []tc{
		{name: "ready", ready: ToolYes, wantBinFound: true},
		{name: "mode 0400 ok", mut: func(h, _ string) { _ = os.Chmod(OpSATokenPath(h), 0o400) }, ready: ToolYes, wantBinFound: true},
		{name: "no op-sa", mut: func(_, b string) { _ = os.Remove(filepath.Join(b, OpSABin)) }, ready: ToolNo, why: OpSAReasonNoOpSA},
		{name: "op-sa not executable", mut: func(_, b string) { _ = os.Chmod(filepath.Join(b, OpSABin), 0o644) }, ready: ToolNo, why: OpSAReasonNoOpSA},
		{name: "no op", mut: func(_, b string) { _ = os.Remove(filepath.Join(b, OpBin)) }, ready: ToolNo, why: OpSAReasonNoOp, wantBinFound: true},
		{name: "no token", mut: func(h, _ string) { _ = os.Remove(OpSATokenPath(h)) }, ready: ToolNo, why: OpSAReasonNoToken, wantBinFound: true},
		{name: "symlink token", mut: func(h, _ string) {
			p := OpSATokenPath(h)
			_ = os.Rename(p, p+".real")
			_ = os.Symlink(p+".real", p)
		}, ready: ToolNo, why: OpSAReasonTokenSymlink, wantBinFound: true},
		{name: "directory token", mut: func(h, _ string) {
			p := OpSATokenPath(h)
			_ = os.Remove(p)
			_ = os.Mkdir(p, 0o700)
		}, ready: ToolNo, why: OpSAReasonTokenNotRegular, wantBinFound: true},
		{name: "mode 0644", mut: func(h, _ string) { _ = os.Chmod(OpSATokenPath(h), 0o644) }, ready: ToolNo, why: OpSAReasonTokenMode, wantBinFound: true},
		{name: "mode 0700", mut: func(h, _ string) { _ = os.Chmod(OpSATokenPath(h), 0o700) }, ready: ToolNo, why: OpSAReasonTokenMode, wantBinFound: true},
		{name: "empty", mut: func(h, _ string) { _ = os.Truncate(OpSATokenPath(h), 0) }, ready: ToolNo, why: OpSAReasonTokenEmpty, wantBinFound: true},
		{name: "other owner", uid: uid + 1, ready: ToolNo, why: OpSAReasonTokenOwner, wantBinFound: true},
		{name: "no home", home: "-", ready: ToolUnknown, why: OpSAReasonNoHome},
		{name: "relative home", home: "rel/home", ready: ToolUnknown, why: OpSAReasonNoHome},
		{name: "source cannot lstat", src: statOnly{src}, ready: ToolUnknown, why: OpSAReasonUnobservable, wantBinFound: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home, bin := opsaHost(t)
			if c.mut != nil {
				c.mut(home, bin)
			}
			u := uid
			if c.uid != 0 {
				u = c.uid
			}
			h := home
			switch c.home {
			case "-":
				h = ""
			case "":
			default:
				h = c.home
			}
			s := c.src
			if s == nil {
				s = src
			}
			ready, why, gotBin := OpSAStatus(s, h, []string{bin}, u)
			if ready != c.ready || why != c.why {
				t.Fatalf("got %s/%q want %s/%q", ready, why, c.ready, c.why)
			}
			if c.wantBinFound != (gotBin == filepath.Join(bin, OpSABin)) {
				t.Fatalf("bin %q (want found=%v)", gotBin, c.wantBinFound)
			}
		})
	}
}

func TestCollectSecretFacts(t *testing.T) {
	home, bin := opsaHost(t)
	uid := os.Getuid()
	o := Options{ToolDirs: []string{bin}, UID: &uid, Getenv: func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}}
	facts := map[string]string{}
	collectSecretFacts(RealSource{Root: "/"}, o, facts)
	if facts["secret.op_sa.ready"] != ToolYes {
		t.Fatalf("facts %v", facts)
	}
	if _, ok := facts["secret.op_sa.reason"]; ok {
		t.Fatalf("a ready host carries no reason: %v", facts)
	}
	_ = os.Chmod(OpSATokenPath(home), 0o640)
	facts = map[string]string{}
	collectSecretFacts(RealSource{Root: "/"}, o, facts)
	if facts["secret.op_sa.ready"] != ToolNo || facts["secret.op_sa.reason"] != OpSAReasonTokenMode {
		t.Fatalf("facts %v", facts)
	}
	for k := range facts {
		if k != "secret.op_sa.ready" && k != "secret.op_sa.reason" {
			t.Fatalf("unexpected fact %s", k)
		}
	}
}

func sopsFixture(t *testing.T, uid int) string {
	t.Helper()
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, HgSecretBin), []byte(""), 0o755); err != nil {
		t.Fatal(err)
	}
	secDir := filepath.Join(root, "run", "user", strconv.Itoa(uid), "secrets")
	if err := os.MkdirAll(secDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secDir, 0o700); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(root, SopsSecretsEnvPath(uid))
	if err := os.WriteFile(envFile, []byte("K=V\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestOpSAStatusSopsTmpfs(t *testing.T) {
	uid := os.Getuid()
	home := "/home/tester"
	dirs := []string{"/bin"}

	t.Run("0600 ready without op or op-sa or token", func(t *testing.T) {
		root := sopsFixture(t, uid)
		ready, why, bin := OpSAStatus(FixtureSource{Dir: root}, home, dirs, uid)
		if ready != ToolYes || why != "" || bin != "/bin/hg-secret" {
			t.Fatalf("got %s/%q bin=%q want yes/\"\" bin=/bin/hg-secret", ready, why, bin)
		}
	})

	t.Run("0400 ready without op or op-sa or token", func(t *testing.T) {
		root := sopsFixture(t, uid)
		if err := os.Chmod(filepath.Join(root, SopsSecretsEnvPath(uid)), 0o400); err != nil {
			t.Fatal(err)
		}
		ready, why, bin := OpSAStatus(FixtureSource{Dir: root}, home, dirs, uid)
		if ready != ToolYes || why != "" || bin != "/bin/hg-secret" {
			t.Fatalf("got %s/%q bin=%q want yes/\"\" bin=/bin/hg-secret", ready, why, bin)
		}
	})

	negCases := []struct {
		name string
		uid  int
		mut  func(t *testing.T, root string)
	}{
		{
			name: "symlinked secrets dir",
			mut: func(t *testing.T, root string) {
				secDir := filepath.Dir(filepath.Join(root, SopsSecretsEnvPath(uid)))
				realDir := secDir + ".real"
				if err := os.Rename(secDir, realDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(realDir, secDir); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlinked env file",
			mut: func(t *testing.T, root string) {
				p := filepath.Join(root, SopsSecretsEnvPath(uid))
				if err := os.Rename(p, p+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(p+".real", p); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "0755 secrets dir",
			mut: func(t *testing.T, root string) {
				secDir := filepath.Dir(filepath.Join(root, SopsSecretsEnvPath(uid)))
				if err := os.Chmod(secDir, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "0644 env file",
			mut: func(t *testing.T, root string) {
				if err := os.Chmod(filepath.Join(root, SopsSecretsEnvPath(uid)), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "empty env file",
			mut: func(t *testing.T, root string) {
				if err := os.Truncate(filepath.Join(root, SopsSecretsEnvPath(uid)), 0); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "wrong uid",
			uid:  uid + 1,
			mut: func(t *testing.T, root string) {
				srcDir := filepath.Join(root, "run", "user", strconv.Itoa(uid))
				dstDir := filepath.Join(root, "run", "user", strconv.Itoa(uid+1))
				if err := os.Rename(srcDir, dstDir); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, nc := range negCases {
		t.Run(nc.name, func(t *testing.T) {
			root := sopsFixture(t, uid)
			if nc.mut != nil {
				nc.mut(t, root)
			}
			u := uid
			if nc.uid != 0 {
				u = nc.uid
			}
			ready, _, bin := OpSAStatus(FixtureSource{Dir: root}, home, dirs, u)
			if ready == ToolYes || bin == "/bin/hg-secret" {
				t.Fatalf("expected rejection, got ready=%s bin=%q", ready, bin)
			}
		})
	}
}
