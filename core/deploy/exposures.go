package deploy

import (
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Exposures (D88): n/cf and n/ts publish a service without a public port.
// A service lists the hosts it publishes through one as domains of kind
// "tunnel" naming the exposure instance. The service's router gets those
// hosts as their own route, served over plain HTTP (TLS ends at the exposure,
// as Coolify and Dokploy wire Cloudflare Tunnel to their proxy's port 80);
// the exposure gets a copy of that route and forwards its hosts to the
// router, which keeps doing rules, pages, maintenance and access logs.

// DomainTunnel is the domain kind of a host published through an exposure.
const DomainTunnel = "tunnel"

// ExposureComponents are the ingress components that play the exposure role.
// They are never picked as a service's default router.
var ExposureComponents = map[string]bool{"n/cf": true, "n/ts": true}

// IsExposure reports whether an ingress instance is an exposure.
func IsExposure(ci *domain.ComponentInstance) bool {
	return ci != nil && ExposureComponents[ci.Component]
}

// addTunnelRoutes adds a deployment's tunnel domains to its router's table:
// one HTTP route per target port and exposure, TLS off, tagged with the
// exposure so exposeRoutes can hand it on.
func (e *Engine) addTunnelRoutes(t *ingressv1.RouteSnapshot, d *domain.Deployment, snap *Snapshot, httpEps []*ingressv1.Endpoint, endpoints func(int, string) []*ingressv1.Endpoint) {
	cfg := specOf(snap.Resource).Config
	type key struct {
		port int
		via  string
	}
	hosts := map[key][]string{}
	var keys []key
	for _, dm := range cfg.Domains {
		if dm.Kind != DomainTunnel || dm.Host == "" || dm.Exposure == "" {
			continue
		}
		p := dm.TargetPort
		if p <= 0 {
			p = snap.Port
		}
		if p <= 0 {
			continue
		}
		k := key{p, dm.Exposure}
		if hosts[k] == nil {
			keys = append(keys, k)
		}
		hosts[k] = append(hosts[k], strings.ToLower(dm.Host))
	}
	for _, k := range keys {
		eps := httpEps
		if k.port != snap.Port {
			eps = endpoints(k.port, "http")
		}
		id := d.ResourceID + ":" + strconv.Itoa(k.port) + ":x:" + k.via
		var route *ingressv1.HttpRoute
		for _, r := range t.HttpRoutes {
			if r.Id == id {
				route = r
			}
		}
		if route == nil {
			route = &ingressv1.HttpRoute{Id: id, Hosts: hosts[k], ResourceId: d.ResourceID, Websockets: true, Sticky: cfg.StickySessions,
				Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}, Exposure: k.via,
				TimeoutMs: uint32(setRouteTimeout.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)).Milliseconds())}
			t.HttpRoutes = append(t.HttpRoutes, route)
		}
		route.Endpoints = append(route.Endpoints, eps...)
	}
}

// exposeRoutes copies every router route tagged with an exposure into that
// exposure's table, after the routes are decorated so both agree. An
// exposure that is not an enabled instance gets nothing (its routes still
// sit on the router, harmlessly, until the domain is removed).
func exposeRoutes(tables map[string]*ingressv1.RouteSnapshot, exposures map[string]bool) {
	for id, t := range tables {
		if exposures[id] {
			continue
		}
		for _, r := range t.HttpRoutes {
			if r.Exposure == "" || !exposures[r.Exposure] {
				continue
			}
			x := tables[r.Exposure]
			if x == nil {
				x = &ingressv1.RouteSnapshot{}
				tables[r.Exposure] = x
			}
			x.HttpRoutes = append(x.HttpRoutes, proto.Clone(r).(*ingressv1.HttpRoute))
		}
	}
}
