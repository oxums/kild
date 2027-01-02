//go:build !linux

package bk

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
)

// BuildKit runs on Linux only. Everything here compiles elsewhere so the
// builders can be registered and described (dev mode, the settings form), and
// fails at build time with errLinuxOnly.
var errLinuxOnly = errors.New("BuildKit builds run on Linux only, and this is " + runtime.GOOS + ". In development use b/fake (kild dev), or run kild on a Linux host or in WSL")

func isRoot() bool                        { return false }
func detach(*exec.Cmd)                    {}
func attach(*exec.Cmd)                    {}
func group(*exec.Cmd)                     {}
func lockFile(string) (func(), error)     { return nil, errLinuxOnly }
func tryLock(string) (func(), error)      { return nil, errLinuxOnly }
func freeBytes(string) (uint64, error)    { return 0, errLinuxOnly }
func daemonAlive(int) bool                { return false }
func processStart(pid int) (string, bool) { return "", pid == os.Getpid() }
func stopDaemon(int) error                { return errLinuxOnly }
