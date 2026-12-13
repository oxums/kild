//go:build !linux

package victoria

import (
	"os"
	"syscall"
)

// o/victoria refuses to start off Linux (platformError); these keep it compiling.

func detach() *syscall.SysProcAttr { return nil }

func adoptable(string, string) int { return 0 }

func pidAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	return err == nil && p != nil
}

func terminate(pid int) { kill(pid) }

func kill(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

func diskTotal(string) uint64 { return 0 }
