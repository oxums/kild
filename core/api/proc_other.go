//go:build !unix

package api

import "os/exec"

// isolateGroup: no process groups here; cancelling kills sh only.
func isolateGroup(*exec.Cmd) {}
