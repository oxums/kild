//go:build !linux

package container

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"

	containerd "github.com/containerd/containerd/v2/client"
)

var errNeedsLinux = errors.New("c/container needs Linux (containerd 2, crun or runc, cgroup v2). " +
	"On this OS use c/fake for development, or run `kild agent` on a Linux host, VM or WSL2 distro")

func hostSupported() error { return errNeedsLinux }

type facts struct {
	kernel string
	memory uint64
}

func hostFacts() facts { return facts{} }

func chown(string, uint32, uint32) error { return nil }

func shiftOwnership(string, uint32, uint32) error { return errNeedsLinux }

func dialInNetns(context.Context, int, string) (net.Conn, error) { return nil, errNeedsLinux }

// RunLogDriver only exists on Linux, where containerd runs.
func RunLogDriver(string) {
	fmt.Fprintln(os.Stderr, errNeedsLinux)
	os.Exit(1)
}

func remappedSnapshot(_ context.Context, _ *containerd.Client, _, id string, img containerd.Image, _ uint32) (containerd.NewContainerOpts, bool) {
	return containerd.WithNewSnapshot(id, img), true // never reached: Configure refuses non-Linux hosts
}
