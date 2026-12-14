//go:build !linux

package deploy

import "errors"

// ReadHostMemory is Linux-only; elsewhere the memory pressure policy is off.
func ReadHostMemory() (HostMemory, error) {
	return HostMemory{}, errors.New("host memory pressure is read from /proc on Linux only; on this OS the memory pressure policy is off")
}

func protectSelf(int) error { return nil }
