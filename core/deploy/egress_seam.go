package deploy

import (
	"context"

	"github.com/lu2000luk/kild/core/domain"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// EgressPolicy, when set (core/egress, D89), gives the egress policy a
// workload of resource r is attached with: its allow-list and the path its
// traffic takes. nil policy: the node's default. An error fails the attach,
// so a project bound to a gateway never leaks out through the host.
var EgressPolicy func(ctx context.Context, projectID, envID string, r *domain.Resource) (*networkv1.EgressPolicy, error)
