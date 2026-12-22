//go:build !linux

package microvm

import (
	"fmt"
	"os"
)

// RuntimeMain runs one command of the runtime, on Linux.
func RuntimeMain([]string) int {
	fmt.Fprintln(os.Stderr, "the microVM runtime needs Linux with KVM")
	return 1
}
