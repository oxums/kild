//go:build !unix

package folders

import "io/fs"

func owner(fs.FileInfo) (uid, gid int) { return 0, 0 }
