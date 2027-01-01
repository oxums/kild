//go:build !linux

package container

import (
	"context"
	"errors"
	"net"

	"connectrpc.com/connect"
)

func dialInWorkload(context.Context, uint32, string, uint32) (net.Conn, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("port forwarding needs Linux network namespaces"))
}

func sockets(uint32) ([]sock, error) { return nil, errNeedsLinux }
