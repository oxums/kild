//go:build !unix && !windows

package static

import "os/exec"

func detach(*exec.Cmd) {}
