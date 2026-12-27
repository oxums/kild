//go:build !linux

package agent

import "os/exec"

// The agent is Linux only (requireRoot): elsewhere this only builds, for the tests.

func isRoot() bool { return false }

func isolateCheck(*exec.Cmd, bool) {}

func lowestPriority(int) {}
