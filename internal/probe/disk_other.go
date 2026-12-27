//go:build !(linux || darwin)

package probe

import "errors"

// Statfs is unsupported here: the disk facts stay absent.
func (s RealSource) Statfs(string) (uint64, uint64, error) {
	return 0, 0, errors.New("statfs unsupported on this platform")
}
