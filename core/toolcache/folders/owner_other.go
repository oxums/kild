//go:build !linux && !darwin

package folders

import (
	"io/fs"
	"time"
)

func owner(fs.FileInfo) (uid, gid int) { return 0, 0 }

func changed(i fs.FileInfo) time.Time { return i.ModTime() }
