//go:build !unix

package fsroot

import "io/fs"

func owner(fs.FileInfo) (uint32, uint32) { return 0, 0 }

func canChown() bool { return false }
