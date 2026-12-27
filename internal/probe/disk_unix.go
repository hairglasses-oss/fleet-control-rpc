//go:build linux || darwin

package probe

import "syscall"

// Statfs reports a filesystem's size and the space an unprivileged writer can
// use, for an absolute path under Root.
func (s RealSource) Statfs(p string) (uint64, uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.path(p), &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize)
	return st.Blocks * bs, st.Bavail * bs, nil
}
