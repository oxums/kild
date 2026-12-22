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
// so a project bound to a gateway never leaks out through the host.
var EgressPolicy func(ctx context.Context, projectID, envID string, r *domain.Resource) (*networkv1.EgressPolicy, error)

// ErrEgressUnread wraps an EgressPolicy error that says nothing about the
// policy: its settings could not be read just now.
var ErrEgressUnread = errors.New("the egress settings could not be read")
