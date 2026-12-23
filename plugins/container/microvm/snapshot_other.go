//go:build !linux

package microvm

import (
	"context"
	"errors"
	"os"
)

// Everything about a snapshot's files needs Linux, as the VMs do.
var errNotLinux = errors.New("microVMs need Linux with KVM")

func stamp(string) (fileStamp, error)                                         { return fileStamp{}, errNotLinux }
func used(string) uint64                                                      { return 0 }
func names(string) uint64                                                     { return 1 }
func copySparse(context.Context, string, string) error                        { return errNotLinux }
func extents(context.Context, *os.File, int64, func(at, n int64) error) error { return errNotLinux }
func punch(*os.File, int64, int64) error                                      { return errNotLinux }
func syncAll(...string) error                                                 { return errNotLinux }
func alive(runDir) bool                                                       { return false }
func kernelID() (string, error)                                               { return "", errNotLinux }
func bootID() string                                                          { return "" }
func askMonitor(context.Context, runDir, request) error                       { return errNotLinux }
