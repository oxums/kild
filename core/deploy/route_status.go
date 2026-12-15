package deploy

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Route problems (D78): what the routers say they can't serve, kept from
// every sync (ApplyRoutes' statuses, or GetStatus when the apply failed) and
// shown on the service: a TCP port that can't be opened (in use, no
// privilege), a route left out as invalid, web routes Caddy can't load.
// A change is sent as "routes.status" on the environment's topic.

// RouteError is a route of a service its router can't serve.
type RouteError struct {
	Kind    string `json:"kind" enum:"http,tcp,udp" doc:"http: the web domains on Port; tcp/udp: the public port Port."`
	Port    int    `json:"port" doc:"http: the container port its domains go to; tcp/udp: the public port."`
	Message string `json:"message" doc:"What is wrong, why, and how to fix it, as the router says."`
}

// RouteStatusEvent is the payload of the "routes.status" event (subject: the resource).
type RouteStatusEvent struct {
	ResourceID string       `json:"resourceId"`
	Errors     []RouteError `json:"errors"`
}

type routeInfo struct {
	resID, envID string
	kind         string
	port         int
}

// routeInfos maps every route id of tables to its service and port.
func routeInfos(tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta) map[string]routeInfo {
	out := map[string]routeInfo{}
	for _, t := range tables {
		for _, rt := range t.HttpRoutes {
			port, _ := strconv.Atoi(strings.TrimPrefix(rt.Id, rt.ResourceId+":"))
			out[rt.Id] = routeInfo{resID: rt.ResourceId, envID: meta[rt.ResourceId].EnvironmentID, kind: "http", port: port}
		}
		for _, rt := range t.L4Routes {
			out[rt.Id] = routeInfo{resID: rt.ResourceId, envID: meta[rt.ResourceId].EnvironmentID, kind: rt.Protocol, port: int(rt.Port)}
		}
	}
	return out
}

// routerStatuses is what a router reports after an apply: the response's, or
// GetStatus when the apply failed (a Caddy load error still has statuses).
func routerStatuses(ctx context.Context, res *connect.Response[ingressv1.ApplyRoutesResponse], applyErr error, get func(context.Context) (*connect.Response[ingressv1.GetStatusResponse], error)) []*ingressv1.RouteStatus {
	if applyErr == nil && res != nil {
		return res.Msg.Statuses
	}
	if st, err := get(ctx); err == nil {
		return st.Msg.Statuses
	}
	return nil
}

// noteRouteErrors keeps the routers' errors by resource and emits
// routes.status for each resource whose errors changed. Callers hold routes.mu.
func (e *Engine) noteRouteErrors(ctx context.Context, infos map[string]routeInfo, statuses []*ingressv1.RouteStatus) {
	next := map[string][]RouteError{}
	envOf := map[string]string{}
	for _, st := range statuses {
		in, ok := infos[st.RouteId]
		if !ok || in.resID == "" || st.State != ingressv1.RouteState_ROUTE_STATE_ERROR || st.Message == "" {
			continue
		}
		next[in.resID] = append(next[in.resID], RouteError{Kind: in.kind, Port: in.port, Message: st.Message})
		envOf[in.resID] = in.envID
	}
	for _, list := range next {
		slices.SortFunc(list, func(a, b RouteError) int {
			return strings.Compare(a.Kind+strconv.Itoa(a.Port), b.Kind+strconv.Itoa(b.Port))
		})
	}
	var evs []domain.Event
	for id, list := range next {
		if !slices.Equal(list, e.routes.errors[id]) && envOf[id] != "" {
			evs = append(evs, store.NewEvent(ctx, domain.TopicEnv(envOf[id]), "routes.status", id, RouteStatusEvent{ResourceID: id, Errors: list}))
		}
	}
	for id := range e.routes.errors {
		if _, still := next[id]; !still && e.routes.errEnv[id] != "" {
			evs = append(evs, store.NewEvent(ctx, domain.TopicEnv(e.routes.errEnv[id]), "routes.status", id, RouteStatusEvent{ResourceID: id, Errors: []RouteError{}}))
		}
	}
	e.routes.statusMu.Lock()
	e.routes.errors, e.routes.errEnv = next, envOf
	e.routes.statusMu.Unlock()
	if len(evs) == 0 {
		return
	}
	if err := e.st.Tx(ctx, func(tx store.Tx) error { return tx.Emit(evs...) }); err != nil {
		e.log.Warn("route status events", "err", err)
	}
}

// RouteErrors is what the routers can't serve of a resource, from the last
// route sync (nil: everything is served, or no sync yet).
func (e *Engine) RouteErrors(resID string) []RouteError {
	e.routes.statusMu.Lock()
	defer e.routes.statusMu.Unlock()
	return e.routes.errors[resID]
}
