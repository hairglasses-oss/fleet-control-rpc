package probe

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Readiness of the launcher's 1Password route on this host. A placement
// whose env carries op:// references runs under `op-sa run`, which reads
// ~/.config/op/<OpSAIdentity>.token itself and resolves the references into
// the child's environment. Nothing here reads that file: OpSAStatus stats it
// (metadata only) with the rule op-sa applies before use (a regular file, not
// a symlink, owned by the caller, mode 0600 or 0400, non-empty) and finds the
// op-sa wrapper and the op CLI on the tool search path.
//
// Facts (collectSecretFacts):
//
//	secret.op_sa.ready   yes | no | unknown
//	secret.op_sa.reason  set unless ready is yes; one of OpSAReasons

// OpSAIdentity is the service account a placed command resolves references
// as: read-only, the fleet default (secrets plane, "Identity explicit").
const OpSAIdentity = "fleet-agents-ro"

// Binaries the route needs.
const (
	OpSABin     = "op-sa"
	OpBin       = "op"
	HgSecretBin = "hg-secret"
)

// Reasons for a ready value other than yes.
const (
	OpSAReasonNoHome          = "no-home"
	OpSAReasonNoOpSA          = "no-op-sa"
	OpSAReasonNoOp            = "no-op"
	OpSAReasonNoToken         = "no-token"
	OpSAReasonTokenSymlink    = "token-symlink"
	OpSAReasonTokenNotRegular = "token-not-regular"
	OpSAReasonTokenOwner      = "token-owner"
	OpSAReasonTokenMode       = "token-mode"
	OpSAReasonTokenEmpty      = "token-empty"
	OpSAReasonUnobservable    = "unobservable"
)

// OpSAReasons is the whole reason vocabulary (the controller keeps a copy).
var OpSAReasons = []string{
	OpSAReasonNoHome, OpSAReasonNoOpSA, OpSAReasonNoOp, OpSAReasonNoToken,
	OpSAReasonTokenSymlink, OpSAReasonTokenNotRegular, OpSAReasonTokenOwner,
	OpSAReasonTokenMode, OpSAReasonTokenEmpty, OpSAReasonUnobservable,
}

// Lstatter is the optional no-follow side of a Source; without it a symlink
// check cannot be made and the token reads unobservable.
type Lstatter interface {
	Lstat(path string) (os.FileInfo, error)
}

// Lstat reports file metadata without following a final symlink.
func (s RealSource) Lstat(p string) (os.FileInfo, error) { return os.Lstat(s.path(p)) }

// Lstat reports file metadata under Dir without following a final symlink.
func (f FixtureSource) Lstat(p string) (os.FileInfo, error) {
	return os.Lstat(filepath.Join(f.Dir, p))
}

// OpSATokenPath is where op-sa reads the OpSAIdentity token under home.
func OpSATokenPath(home string) string {
	return filepath.Join(home, ".config", "op", OpSAIdentity+".token")
}

func SopsSecretsEnvPath(uid int) string {
	return filepath.Join("/run/user", strconv.Itoa(uid), "secrets", "hg-secrets.env")
}

func sopsTmpfsStatus(src Source, dirs []string, uid int) (string, bool) {
	bin, _, present := resolveTool(src, dirs, HgSecretBin)
	if present != ToolYes {
		return "", false
	}
	ls, can := src.(Lstatter)
	if !can {
		return "", false
	}
	envPath := SopsSecretsEnvPath(uid)
	dirInfo, err := ls.Lstat(filepath.Dir(envPath))
	if err != nil || dirInfo.Mode()&fs.ModeSymlink != 0 || !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o700 {
		return "", false
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || int(dirStat.Uid) != uid {
		return "", false
	}
	fileInfo, err := ls.Lstat(envPath)
	if err != nil || fileInfo.Mode()&fs.ModeSymlink != 0 || !fileInfo.Mode().IsRegular() {
		return "", false
	}
	fileStat, ok := fileInfo.Sys().(*syscall.Stat_t)
	if !ok || int(fileStat.Uid) != uid {
		return "", false
	}
	if p := fileInfo.Mode().Perm(); p != 0o600 && p != 0o400 {
		return "", false
	}
	if fileInfo.Size() == 0 {
		return "", false
	}
	return bin, true
}

// ToolSearchDirs is the directory list the tool facts search (exported for
// the launcher, which resolves op-sa the same way).
func ToolSearchDirs(o Options) []string { return toolSearchDirs(o) }

// OpSAStatus is the shared readiness rule. bin is the absolute op-sa path
// when found. ready is unknown when something could not be observed, never
// yes on a guess.
func OpSAStatus(src Source, home string, dirs []string, uid int) (ready, reason, bin string) {
	if home == "" || !filepath.IsAbs(home) {
		return ToolUnknown, OpSAReasonNoHome, ""
	}
	if bin, ok := sopsTmpfsStatus(src, dirs, uid); ok {
		return ToolYes, "", bin
	}
	bin, _, present := resolveTool(src, dirs, OpSABin)
	switch present {
	case ToolNo:
		return ToolNo, OpSAReasonNoOpSA, ""
	case ToolUnknown:
		return ToolUnknown, OpSAReasonUnobservable, ""
	}
	switch _, _, p := resolveTool(src, dirs, OpBin); p {
	case ToolNo:
		return ToolNo, OpSAReasonNoOp, bin
	case ToolUnknown:
		return ToolUnknown, OpSAReasonUnobservable, bin
	}
	ls, can := src.(Lstatter)
	if !can {
		return ToolUnknown, OpSAReasonUnobservable, bin
	}
	fi, err := ls.Lstat(OpSATokenPath(home))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ToolNo, OpSAReasonNoToken, bin
	case err != nil:
		return ToolUnknown, OpSAReasonUnobservable, bin
	case fi.Mode()&fs.ModeSymlink != 0:
		return ToolNo, OpSAReasonTokenSymlink, bin
	case !fi.Mode().IsRegular():
		return ToolNo, OpSAReasonTokenNotRegular, bin
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !ok:
		return ToolUnknown, OpSAReasonUnobservable, bin
	case int(st.Uid) != uid:
		return ToolNo, OpSAReasonTokenOwner, bin
	}
	if p := fi.Mode().Perm(); p != 0o600 && p != 0o400 {
		return ToolNo, OpSAReasonTokenMode, bin
	}
	if fi.Size() == 0 {
		return ToolNo, OpSAReasonTokenEmpty, bin
	}
	return ToolYes, "", bin
}

// collectSecretFacts adds the secret.op_sa.* facts. It never touches a label,
// the seats or Errors, and never opens the token file.
func collectSecretFacts(src Source, o Options, facts map[string]string) {
	ready, reason, _ := OpSAStatus(src, o.getenv("HOME"), toolSearchDirs(o), o.uid())
	facts["secret.op_sa.ready"] = ready
	if ready != ToolYes {
		facts["secret.op_sa.reason"] = reason
	}
}
