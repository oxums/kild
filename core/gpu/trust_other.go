//go:build !linux

package gpu

import (
	"context"
	"errors"
	"io/fs"
)

var errLinux = errors.New("GPUs are given to containers on Linux only")

func rootOnly(string) error { return errLinux }

func node(string) (major, minor int64, mode fs.FileMode, err error) { return 0, 0, 0, errLinux }

func makeNode(Node) (string, error) { return "", errLinux }

func lock(context.Context, string) (func(), error) { return nil, errLinux }
