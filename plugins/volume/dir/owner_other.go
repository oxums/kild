//go:build !unix

package dir

import "io/fs"

// Windows has no uid/gid owners: SetOwner says so instead of pretending.
const ownersSupported = false

func ownerOf(fs.FileInfo) (uid, gid uint32, ok bool) { return 0, 0, false }
