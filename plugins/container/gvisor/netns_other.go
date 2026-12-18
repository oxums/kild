//go:build !linux

package gvisor

import (
	"context"
	"errors"
)

func ipIn(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("network namespaces exist on Linux only")
}
