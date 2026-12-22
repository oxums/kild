package deploy

import (
	"context"
	"errors"

	"github.com/lu2000luk/kild/core/domain"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// EgressPolicy, when set (core/egress, D89), gives the egress policy a
// workload of resource r is attached with: its allow-list and the path its
// traffic takes. nil policy: the node's default. An error fails the attach,
// so a project bound to a gateway never leaks out through the host. A workload
// on another node asks with OnNode.
var EgressPolicy func(ctx context.Context, projectID, envID string, r *domain.Resource) (*networkv1.EgressPolicy, error)

// ErrEgressUnread wraps an EgressPolicy error that says nothing about the
// policy: its settings could not be read just now.
var ErrEgressUnread = errors.New("the egress settings could not be read")

type egressNode struct{}

// OnNode names the node a workload runs on for EgressPolicy, whose path is that
// node's own: one tunnel key must never be used on two machines (D353). "", or
// no OnNode: the server's own machine.
func OnNode(ctx context.Context, node string) context.Context {
	return context.WithValue(ctx, egressNode{}, node)
}

// NodeOf is the node OnNode named, "" for the server's own machine.
func NodeOf(ctx context.Context) string {
	node, _ := ctx.Value(egressNode{}).(string)
	return node
}
