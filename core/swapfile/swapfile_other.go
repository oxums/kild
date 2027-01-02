//go:build !linux

package swapfile

import (
	"context"

	"github.com/lu2000luk/kild/core/hostmem"
)

// Here is this machine, where only Linux takes swap files.
func Here() Machine {
	no := &Problem{Code: NotLinux}
	return Machine{
		Blocked:   func(string) *Problem { return no },
		Areas:     func() []hostmem.SwapArea { return nil },
		Free:      func(string) uint64 { return 0 },
		Available: func() uint64 { return 0 },
		Make:      func(context.Context, string, uint64) error { return no },
		On:        func(context.Context, string) error { return no },
		Off:       func(context.Context, string) error { return no },
		Emptying:  func() bool { return false },
		Ahead:     func(func() bool) {},
		Back:      func() uint64 { return 0 },
	}
}
