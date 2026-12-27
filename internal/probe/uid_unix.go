//go:build unix

package probe

import (
	"os"
	"syscall"
)

// ownerUID is the numeric owner of fi, ok false when the platform hides it.
func ownerUID(fi os.FileInfo) (int, bool) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), true
	}
	return 0, false
}
