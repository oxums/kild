//go:build !unix

package image

import "os"

// allocated is unknown off Unix: usage then shows the volume's size.
func allocated(os.FileInfo) (uint64, bool) { return 0, false }
