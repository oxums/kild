//go:build linux

package gvisor

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// ipIn runs `ip args` inside the network namespace at path, from an OS thread
// that joined it: a child process starts in its parent thread's namespaces.
// The thread stays locked and is discarded when the goroutine ends, so no
// other goroutine ever runs in that namespace (as c/container's nsDial).
func ipIn(ctx context.Context, path string, args ...string) ([]byte, error) {
	type result struct {
		out []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the runtime retires the thread
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			ch <- result{nil, err}
			return
		}
		err = unix.Setns(fd, unix.CLONE_NEWNET)
		_ = unix.Close(fd)
		if err != nil {
			ch <- result{nil, fmt.Errorf("join the network namespace: %w", err)}
			return
		}
		out, err := exec.CommandContext(ctx, "ip", args...).Output()
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		ch <- result{out, err}
	}()
	r := <-ch
	return r.out, r.err
}
