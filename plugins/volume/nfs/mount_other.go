//go:build !linux

package nfs

import (
	"context"
	"errors"
)

// checkMounts is off: other systems have no /proc/self/mountinfo, so the
// existing mode takes the directory as it is (dev mode and tests).
const checkMounts = false

func mountAt(string) (string, string, bool) { return "", "", false }

func mountNFS(context.Context, Config, string) error {
	return errors.New("v/nfs mounts NFS exports on Linux only. On this system, mount the export yourself and set the mount mode to existing")
}
