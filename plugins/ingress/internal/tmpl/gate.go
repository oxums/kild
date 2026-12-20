package tmpl

import (
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"

	rules "github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The edge gate in the template routers (D197). The decision service runs
// it: rate_limit and challenge rules inside core/router.EvaluateGate, the
// later checks (waf, access) after the rules. The reserved path is a
// location of its own on each gated host (build adds it, with no upstream),
// so the router sends it with its body to the decision service, which
// forwards it to the core.
//
// nginx asks twice for a request it refuses (auth_request, then
// error_page to /render): the second ask only peeks at the counters, so a
// refused request counts once.
//
// The body limit (HttpRoute.max_body_bytes) is nginx's client_max_body_size.
// shortcut: n/traefik and n/envoy do not enforce it (the decision service
// never sees the body or its length); upgrade with Traefik's buffering
// middleware and Envoy's buffer filter when someone needs it there.
//
// shortcut: the template routers' access lines carry no country or gate
// field (the templates log nginx's, Traefik's and Envoy's own fields, and
// admins may have edited them); n/caddy's do. Upgrade when analytics needs
// countries from these routers: log the decision service's X-Kild-Gate.

var edgeGate = gate.New()

// gateCaps adds what the gate runs to a flavor's own fields and actions.
func gateCaps(f *Flavor) (fields, actions []string) {
	fields = append(slices.Clone(f.Fields), "country")
	actions = append(slices.Clone(f.Actions), rules.GateActions...)
	return fields, actions
}

// trustedIP is the client address the gate keys on. nginx sets X-Real-Ip
// from $remote_addr on every request to the decision service; Traefik
// (trustForwardHeader false) and Envoy (use_remote_address) put the peer
// last in X-Forwarded-For, after anything the client sent. So a client's
// own X-Forwarded-For or X-Real-Ip never chooses its bucket.
func trustedIP(flavor string, r *http.Request) string {
	if flavor == "nginx" {
		if v := r.Header.Get("X-Real-Ip"); v != "" {
			return v
		}
	} else if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		parts := strings.Split(strings.Join(xff, ","), ",")
		if v := strings.TrimSpace(parts[len(parts)-1]); v != "" {
			return v
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// reserved answers a request for the reserved path on a gated host by
// forwarding it to the core; false: not one.
func (d *responder) reserved(w http.ResponseWriter, r *http.Request) bool {
	t := d.table.Load()
	if t == nil {
		return false
	}
	host := firstNonEmpty(r.Header.Get("X-Forwarded-Host"), r.Host)
	for i := range t.routes {
		rt := t.routes[i].rt
		if rt.GateJson == "" || !hostMatches(rt.Hosts, host) {
			continue
		}
		cfg, err := edgeGate.Route(rt.GateJson)
		if err != nil || cfg == nil || !cfg.IsReserved(r.URL.Path) {
			continue
		}
		r.Host = host
		gate.Forward(cfg, trustedIP(d.flavor, r), firstNonEmpty(r.Header.Get("X-Forwarded-Proto"), "http")).ServeHTTP(w, r)
		return true
	}
	return false
}

func hostMatches(hosts []string, host string) bool {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	for _, h := range hosts {
		h = strings.ToLower(h)
		if h == host || strings.HasPrefix(h, "*.") && strings.HasSuffix(host, h[1:]) {
			return true
		}
	}
	return false
}

// addReserved gives each host of a gated route the reserved path's own
// location, once: no upstream, so the router sends it, body and all, to
// the decision service, which forwards it to the core.
func addReserved(s *ingressv1.RouteSnapshot, routes []*Route, servers map[string]*Server) {
	for i, rt := range s.GetHttpRoutes() {
		cfg, err := gate.Parse(rt.GateJson)
		if err != nil || cfg == nil || i >= len(routes) {
			continue
		}
		r := routes[i]
		for _, h := range rt.Hosts {
			sv := servers[fmt.Sprint(r.TLS, strings.ToLower(h))]
			if sv == nil || slices.ContainsFunc(sv.Locations, func(l *Route) bool { return l.Prefix == cfg.ReservedPath() }) {
				continue
			}
			sv.Locations = append(sv.Locations, &Route{ID: rt.Id, Name: r.Name + "_kild", Hosts: rt.Hosts, Prefix: cfg.ReservedPath(), TLS: r.TLS})
		}
	}
}
