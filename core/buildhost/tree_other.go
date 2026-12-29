//go:build !linux

package buildhost

import (
	"errors"
	"os"
	"runtime"
)

var errLinuxOnly = errors.New("builds need Linux, and this is " + runtime.GOOS)

func (h *Host) isolated(*place, string, string) (*tree, error) { return nil, errLinuxOnly }
func (h *Host) sweep()                                         {}
func (h *Host) clean(string)                                   {}

// Check is why nothing can be built on this machine.
func (h *Host) Check() (code, detail string) { return NotLinux, runtime.GOOS }

// Init runs on Linux only.
func Init([]string) error { return errLinuxOnly }

func makeDir(dir string) error { return os.MkdirAll(dir, 0o700) }
