package deploy

import (
	"context"
	"net"
	"testing"
)

// SetDialReplica replaces how the engine tries a function's port, for one test.
func SetDialReplica(t *testing.T, f func(ctx context.Context, network, addr string) (net.Conn, error)) {
	prev := dialReplica
	dialReplica = f
	t.Cleanup(func() { dialReplica = prev })
}
