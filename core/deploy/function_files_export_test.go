package deploy

import (
	"context"
	"net"
	"syscall"
	"testing"
)

// No test reaches for a real address: the fake backend's are somebody's network.
func init() {
	dialReplica = func(context.Context, string, string) (net.Conn, error) { return nil, syscall.EHOSTUNREACH }
}

// SetDialReplica replaces how the engine tries a function's port, for one test.
func SetDialReplica(t *testing.T, f func(ctx context.Context, network, addr string) (net.Conn, error)) {
	prev := dialReplica
	dialReplica = f
	t.Cleanup(func() { dialReplica = prev })
}
