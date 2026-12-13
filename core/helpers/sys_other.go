//go:build !unix && !windows

package helpers

import (
	"errors"
	"os"
)

var errDiskFullWindows = errors.New("unused here")

// shortcut: no free-space query or cross-process lock on this OS; Kild only ships for unix and windows.
func freeSpace(string) (uint64, error) { return 0, errors.ErrUnsupported }
func tryLock(*os.File) (bool, error)   { return true, nil }
func unlock(*os.File) error            { return nil }
