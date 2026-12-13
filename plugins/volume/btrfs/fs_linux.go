package btrfs

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Filesystem magics from statfs(2) / linux/magic.h.
var magics = map[int64]string{
	0x9123683E: "btrfs", 0xEF53: "ext4", 0x58465342: "xfs", 0x01021994: "tmpfs", 0x794C7630: "overlayfs",
	0x2FC12FC1: "zfs", 0x01021997: "9p (a WSL or VM share)", 0x6969: "nfs", 0x65735546: "fuse", 0x5346544E: "ntfs",
}

func fsType(path string) (string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "", err
	}
	if name, ok := magics[int64(st.Type)]; ok { //nolint:unconvert // Type's width differs per arch
		return name, nil
	}
	return fmt.Sprintf("an unknown filesystem (magic %#x)", st.Type), nil
}

// isSubvolume: every btrfs subvolume's root directory is inode 256
// (BTRFS_FIRST_FREE_OBJECTID), the check Docker's btrfs driver uses too.
func isSubvolume(path string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	return st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Ino == 256, nil
}
