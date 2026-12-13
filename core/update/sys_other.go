//go:build !unix

package update

import "errors"

func freeSpace(string) (uint64, error) { return 0, errors.ErrUnsupported }

func (Host) Owner(string) (int, int, error) { return -1, -1, nil }

// lockFile is a no-op off unix: the updater only runs on Linux (preflight says so).
func lockFile(string) (func(), error) { return func() {}, nil }
