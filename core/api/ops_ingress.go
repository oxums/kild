package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/deploy"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Exposures (D88): n/cf and n/ts publish services with no public port. A
// service adds a domain of kind "tunnel" naming one; this lists them for that
// picker and for the router screens, with what each publishes right now.

// ExposureRouteView is one route an exposure publishes.
type ExposureRouteView struct {
	RouteID    string   `json:"routeId"`
	ResourceID string   `json:"resourceId,omitempty"`
	State      string   `json:"state" enum:"pending,ready,error,unknown"`
	PublicURLs []string `json:"publicUrls"`
	Message    string   `json:"message,omitempty" doc:"What is missing and how to fix it."`
}

// ExposureView is one exposure instance.
type ExposureView struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Component    string              `json:"component" doc:"n/cf or n/ts."`
	Enabled      bool                `json:"enabled"`
	IsDefault    bool                `json:"isDefault"`
	HostSuffixes []string            `json:"hostSuffixes" doc:"Hosts it can publish end in one of these (n/cf: the zone; n/ts: the tailnet's MagicDNS name). Empty: any, or not known yet."`
	Routes       []ExposureRouteView `json:"routes"`
	Unreachable  string              `json:"unreachable,omitempty" doc:"Why it could not be asked (stopped, crashed, still starting)."`
}

var routeStates = map[ingressv1.RouteState]string{ingressv1.RouteState_ROUTE_STATE_PENDING: "pending", ingressv1.RouteState_ROUTE_STATE_READY: "ready", ingressv1.RouteState_ROUTE_STATE_ERROR: "error"}

func (s *Server) exposureViews(ctx context.Context) ([]ExposureView, error) {
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	if err != nil {
		return nil, err
	}
	out := []ExposureView{}
	for _, ci := range insts {
		if !deploy.IsExposure(ci) {
			continue
		}
		v := ExposureView{ID: ci.ID, Name: ci.Name, Component: ci.Component, Enabled: ci.Enabled, IsDefault: ci.IsDefault, HostSuffixes: []string{}, Routes: []ExposureRouteView{}}
		if ci.Enabled {
			s.fillExposure(ctx, &v)
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) fillExposure(ctx context.Context, v *ExposureView) {
	c, err := s.deploy.Components().Ingress(v.ID)
	if err != nil {
		v.Unreachable = err.Error()
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	caps, err := c.GetCapabilities(cctx, connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
	if err != nil {
		v.Unreachable = "it did not answer (" + err.Error() + "); open it in Settings → Components for its state and logs"
		return
	}
	v.HostSuffixes = append(v.HostSuffixes, caps.Msg.GetCapabilities().GetHostSuffixes()...)
	st, err := c.GetStatus(cctx, connect.NewRequest(&ingressv1.GetStatusRequest{}))
	if err != nil {
		return
	}
	for _, r := range st.Msg.Statuses {
		state := routeStates[r.State]
		if state == "" {
			state = "unknown"
		}
		rv := ExposureRouteView{RouteID: r.RouteId, State: state, PublicURLs: r.PublicUrls, Message: r.Message}
		if rv.PublicURLs == nil {
			rv.PublicURLs = []string{}
		}
		if i := strings.IndexByte(r.RouteId, ':'); i > 0 {
			rv.ResourceID = r.RouteId[:i]
		}
		v.Routes = append(v.Routes, rv)
	}
}

func (s *Server) registerIngress() {
	tags := []string{"Router"}
	type listOut struct {
		Body struct {
			Items []ExposureView `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-exposures", Method: http.MethodGet, Path: "/v1/ingress/exposures", Tags: tags,
		Summary: "Cloudflare Tunnel and Tailscale exposures",
		Description: "Every exposure instance (n/cf, n/ts) with the host suffixes it can publish and the routes it publishes now. " +
			"A service publishes a host through one with a domain {\"kind\":\"tunnel\",\"exposure\":\"<id>\",\"host\":\"app.example.com\"}: no port opens on this host."},
		func(ctx context.Context, _ *struct{}) (*listOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			items, err := s.exposureViews(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			out.Body.Items = items
			return out, nil
		})
}
