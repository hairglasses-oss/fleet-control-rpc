package discover

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Proc reads a procfs tree. Root is "/proc" in production and a fixture in tests.
type Proc struct {
	Root string
}

// errNoProc is returned when the pid directory does not exist.
var errNoProc = errors.New("no such pid")

// StartTime returns /proc/<pid>/stat field 22 (starttime, clock ticks since
// boot) as the string the Claude registry stores in procStart. The comm field
// may contain spaces and parentheses, so the parse starts after the last ')'.
func (p Proc) StartTime(pid int) (string, error) {
	b, err := os.ReadFile(filepath.Join(p.Root, strconv.Itoa(pid), "stat"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errNoProc
		}
		return "", err
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 > len(b) {
		return "", fmt.Errorf("pid %d: stat has no comm terminator", pid)
	}
	// After ')' the fields are: state(3) ppid(4) ... starttime(22). So field 22
	// is index 22-3 = 19 in the slice after the comm.
	rest := strings.Fields(string(b[i+1:]))
	if len(rest) < 20 {
		return "", fmt.Errorf("pid %d: stat has %d fields after comm, want >= 20", pid, len(rest))
	}
	return rest[19], nil
}

// PPID returns the parent pid from /proc/<pid>/stat field 4.
func (p Proc) PPID(pid int) (int, error) {
	b, err := os.ReadFile(filepath.Join(p.Root, strconv.Itoa(pid), "stat"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, errNoProc
		}
		return 0, err
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, fmt.Errorf("pid %d: stat has no comm terminator", pid)
	}
	rest := strings.Fields(string(b[i+1:]))
	if len(rest) < 2 {
		return 0, fmt.Errorf("pid %d: stat too short", pid)
	}
	return strconv.Atoi(rest[1])
}

// Comm returns /proc/<pid>/comm without the trailing newline.
func (p Proc) Comm(pid int) (string, error) {
	b, err := os.ReadFile(filepath.Join(p.Root, strconv.Itoa(pid), "comm"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errNoProc
		}
		return "", err
	}
	return strings.TrimRight(string(b), "\n"), nil
}

// Cmdline returns argv of the process.
func (p Proc) Cmdline(pid int) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(p.Root, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errNoProc
		}
		return nil, err
	}
	parts := bytes.Split(bytes.TrimRight(b, "\x00"), []byte{0})
	out := make([]string, 0, len(parts))
	for _, x := range parts {
		out = append(out, string(x))
	}
	return out, nil
}

// Cwd returns the target of /proc/<pid>/cwd. An unreadable link (another
// user's process, or a fixture without one) returns "" and the error.
func (p Proc) Cwd(pid int) (string, error) {
	return os.Readlink(filepath.Join(p.Root, strconv.Itoa(pid), "cwd"))
}

// Pids lists numeric entries of the proc root.
func (p Proc) Pids() ([]int, error) {
	ents, err := os.ReadDir(p.Root)
	if err != nil {
		return nil, err
	}
	out := make([]int, 0, len(ents))
	for _, e := range ents {
		n, err := strconv.Atoi(e.Name())
		if err != nil || n <= 0 {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

// Alive reports whether pid exists AND its starttime equals want. A pid whose
// starttime differs has been reused; it is not the registered process. A
// readable /proc with no such pid is a definite "dead"; any other read error is
// returned so the caller records UNKNOWN rather than dead.
func (p Proc) Alive(pid int, want string) (bool, error) {
	got, err := p.StartTime(pid)
	if errors.Is(err, errNoProc) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return got == want, nil
}
