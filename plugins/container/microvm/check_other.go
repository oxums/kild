//go:build !linux

package microvm

import (
	"context"
	"errors"
	"runtime"

	"github.com/lu2000luk/kild/sdk/go/require"
)

func thisHost() host {
	return host{os: runtime.GOOS, arch: runtime.GOARCH, read: func(string) string { return "" }, exists: func(string) bool { return false },
		missing: func(require.Requirement) bool { return true }, kvm: func() error { return errors.New("no KVM") }}
}

func probeNet(context.Context) error { return errors.New("needs Linux") }

func (s *settings) testVM(context.Context) (string, error) { return "", errors.New("needs Linux") }
