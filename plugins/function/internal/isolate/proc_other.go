//go:build !linux && !windows

package isolate

import "os/exec"

func setProcAttrs(*exec.Cmd) {}

// shortcut: on macOS and BSD a crashed server leaves its runtimes running until they are stopped by hand; add a kqueue NOTE_EXIT watcher when Kild supports those hosts.
func tieToServer(*exec.Cmd) {}
