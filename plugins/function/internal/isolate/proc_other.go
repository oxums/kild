//go:build !linux && !windows

package isolate

import "os/exec"

// SetProcAttrs has nothing to set here.
func SetProcAttrs(*exec.Cmd) {}

// TieToServer does nothing here.
//
// shortcut: on macOS and BSD a crashed server leaves its runtimes running until they are stopped by hand; add a kqueue NOTE_EXIT watcher when Kild supports those hosts.
func TieToServer(*exec.Cmd) {}
