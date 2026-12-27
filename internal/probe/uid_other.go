//go:build !unix

package probe

import "os"

func ownerUID(os.FileInfo) (int, bool) { return 0, false }
