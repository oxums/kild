//go:build !linux

package btrfs

import (
	"errors"
	"os"
)

func fsType(string) (string, error) { return "", errors.New("v/btrfs needs Linux") }

func isSubvolume(path string) (bool, error) {
	_, err := os.Lstat(path)
	return false, err
}
