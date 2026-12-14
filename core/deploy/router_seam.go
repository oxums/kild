package deploy

import (
	"context"

	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// RouteMeta says where an HTTP route's resource lives.
type RouteMeta struct {
	ProjectID, EnvironmentID, ResourceID, Name string
}

// DecorateRoutes, when set, adds router rules, custom pages, maintenance and
// uploaded certificates to the computed route tables (core/router/edge). meta
// and ups are keyed by resource id; ups holds every HTTP service's endpoints,
// public or not, for rules that route to another service.
var DecorateRoutes func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta, ups map[string][]*ingressv1.Endpoint)

// ResyncRoutes sends every router its table again soon (rules, maintenance or
// a certificate changed).
func (e *Engine) ResyncRoutes() { e.routes.request() }

func resourceName(r *domain.Resource) string {
	if r == nil {
		return ""
	}
	return r.Name
}
