package caddy

import (
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The router keeps no Caddyfile: every applied snapshot becomes one Caddy JSON
// config (https://caddyserver.com/docs/json/), loaded with caddy.Load, which
// swaps configs gracefully without dropping connections. Caddy then obtains
// and renews certificates itself (CertMagic): hosts under the internal
// suffixes (*.localhost in development) from its own local CA, every other
// host from the ACME CA, which is Let's Encrypt by default or Pebble in tests.

type obj = map[string]any

const accessLogger = "kild" // access logs go to http.log.access.kild

func dur(ms int) string { return strconv.Itoa(ms) + "ms" }

// internalHost reports whether a host gets its certificate from the local CA.
func (c *Config) internalHost(h string) bool {
	h = strings.ToLower(h)
	for _, s := range c.InternalSuffixes {
		s = strings.ToLower(s)
		if s != "" && (strings.HasSuffix(h, s) || h == strings.TrimPrefix(s, ".")) {
			return true
		}
	}
	return c.PublicIssuer == "internal"
}

func tlsOff(rt *ingressv1.HttpRoute) bool {
	return rt.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_OFF
}

// liveEndpoints are the endpoints new requests may go to: active (and the
// activator), else draining ones as a last resort.
func liveEndpoints(eps []*ingressv1.Endpoint) []*ingressv1.Endpoint {
	var live, draining []*ingressv1.Endpoint
	for _, e := range eps {
		switch e.State {
		case ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR:
			live = append(live, e)
		case ingressv1.EndpointState_ENDPOINT_STATE_DRAINING:
			draining = append(draining, e)
		}
	}
	if len(live) == 0 {
		return draining
	}
	return live
}

// pathMatch turns a prefix into Caddy path patterns: "/api" matches /api and
// /api/..., never /apix.
func pathMatch(prefix string) []string {
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" {
		return nil
	}
	return []string{prefix, prefix + "/*"}
}

func (c *Config) route(rt *ingressv1.HttpRoute) obj {
	match := obj{"host": rt.Hosts}
	if p := pathMatch(rt.PathPrefix); p != nil {
		match["path"] = p
	}
	handle := []any{
		obj{"handler": "log_append", "key": "kild_route", "value": rt.Id},
		obj{"handler": "log_append", "key": "kild_upstream", "value": "{http.reverse_proxy.upstream.hostport}"},
		obj{"handler": "log_append", "key": "kild_upstream_ms", "value": "{http.reverse_proxy.upstream.latency_ms}"},
		obj{"handler": "log_append", "key": "kild_trace", "value": "{http.request.header.traceparent}"},
	}
	if len(rt.ResponseHeaders) > 0 {
		set := obj{}
		for k, v := range rt.ResponseHeaders {
			set[k] = []string{v}
		}
		handle = append(handle, obj{"handler": "headers", "response": obj{"set": set, "deferred": true}})
	}
	eps := liveEndpoints(rt.Endpoints)
	switch {
	case rt.RedirectTo != "":
		handle = append(handle, obj{"handler": "static_response", "status_code": 308,
			"headers": obj{"Location": []string{strings.TrimSuffix(rt.RedirectTo, "/") + "{http.request.uri}"}}})
	case len(eps) == 0:
		handle = append(handle, obj{"handler": "static_response", "status_code": 502, "headers": obj{"Content-Type": []string{"text/plain; charset=utf-8"}, "Retry-After": []string{"5"}},
			"body": "Kild: {http.request.host} has no running deployment right now. Deploy the service, or open its logs in Kild to see why it stopped.\n"})
	default:
		ups := make([]any, len(eps))
		weighted := false
		weights := make([]int, len(eps))
		for i, e := range eps {
			ups[i] = obj{"dial": e.Address}
			weights[i] = int(max(1, e.Weight))
			weighted = weighted || e.Weight > 1
		}
		transport := obj{"protocol": "http", "dial_timeout": dur(c.DialTimeoutMillis)}
		if rt.TimeoutMs > 0 {
			transport["response_header_timeout"] = dur(int(rt.TimeoutMs))
		}
		rp := obj{"handler": "reverse_proxy", "upstreams": ups, "transport": transport}
		switch {
		case rt.Sticky:
			rp["load_balancing"] = obj{"selection_policy": obj{"policy": "cookie", "name": "kild_sticky"}}
		case weighted:
			rp["load_balancing"] = obj{"selection_policy": obj{"policy": "weighted_round_robin", "weights": weights}}
		default:
			rp["load_balancing"] = obj{"selection_policy": obj{"policy": "round_robin"}}
		}
		if len(rt.RequestHeaders) > 0 {
			set := obj{}
			for k, v := range rt.RequestHeaders {
				set[k] = []string{v}
			}
			rp["headers"] = obj{"request": obj{"set": set}}
		}
		handle = append(handle, rp)
	}
	return obj{"match": []any{match}, "handle": handle, "terminal": true}
}

// notFound answers hosts no route claims, instead of an empty response.
var notFound = obj{"handle": []any{obj{"handler": "static_response", "status_code": 404, "headers": obj{"Content-Type": []string{"text/plain; charset=utf-8"}},
	"body": "Kild: no service is published at {http.request.host}. Add this domain in a service's Settings → Networking.\n"}}}

// sortRoutes puts the most specific routes first: exact hosts before
// wildcards, longer path prefixes before shorter ones.
func sortRoutes(rs []*ingressv1.HttpRoute) []*ingressv1.HttpRoute {
	out := append([]*ingressv1.HttpRoute(nil), rs...)
	wild := func(r *ingressv1.HttpRoute) bool {
		for _, h := range r.Hosts {
			if strings.HasPrefix(h, "*") {
				return true
			}
		}
		return false
	}
	sort.SliceStable(out, func(i, j int) bool {
		if wi, wj := wild(out[i]), wild(out[j]); wi != wj {
			return wj
		}
		return len(strings.TrimSuffix(out[i].PathPrefix, "/")) > len(strings.TrimSuffix(out[j].PathPrefix, "/"))
	})
	return out
}

// caddyJSON renders the whole Caddy config for a snapshot.
func (c *Config) caddyJSON(snap *ingressv1.RouteSnapshot, storage string) ([]byte, error) {
	var secure, plain []any
	var internal, public []string
	seen := map[string]bool{}
	for _, rt := range sortRoutes(snap.GetHttpRoutes()) {
		if tlsOff(rt) {
			plain = append(plain, c.route(rt))
			continue
		}
		secure = append(secure, c.route(rt))
		for _, h := range rt.Hosts {
			if seen[h] {
				continue
			}
			seen[h] = true
			if c.internalHost(h) {
				internal = append(internal, h)
			} else {
				public = append(public, h)
			}
		}
	}
	listen := func(port int) []string { return []string{net.JoinHostPort(c.BindHost, strconv.Itoa(port))} }
	servers := obj{}
	if len(secure) > 0 {
		servers["kild_https"] = obj{"listen": listen(c.HTTPSPort), "routes": append(secure, notFound), "logs": obj{"default_logger_name": accessLogger}}
	}
	if len(plain) > 0 {
		servers["kild_http"] = obj{"listen": listen(c.HTTPPort), "routes": append(plain, notFound), "logs": obj{"default_logger_name": accessLogger}}
	}
	var policies []any
	if len(internal) > 0 {
		policies = append(policies, obj{"subjects": internal, "issuers": []any{obj{"module": "internal"}}})
	}
	if len(public) > 0 {
		acme := obj{"module": "acme", "ca": c.ACMECA}
		if c.ACMEEmail != "" {
			acme["email"] = c.ACMEEmail
		}
		if c.ACMETrustedRoots != "" {
			acme["trusted_roots_pem_files"] = []string{c.ACMETrustedRoots}
		}
		policies = append(policies, obj{"subjects": public, "issuers": []any{acme}})
	}
	apps := obj{
		"pki": obj{"certificate_authorities": obj{"local": obj{"install_trust": c.InstallTrust, "name": "Kild Local CA"}}},
	}
	if len(servers) > 0 {
		apps["http"] = obj{"http_port": c.HTTPPort, "https_port": c.HTTPSPort, "servers": servers}
	}
	if len(policies) > 0 {
		apps["tls"] = obj{"automation": obj{"policies": policies}}
	}
	cfg := obj{
		"admin":   obj{"disabled": true, "config": obj{"persist": false}},
		"storage": obj{"module": "file_system", "root": storage},
		"logging": obj{"logs": obj{
			"default": obj{"writer": obj{"output": "kild", "stream": "log"}, "encoder": obj{"format": "json"}, "level": c.LogLevel,
				"exclude": []string{"http.log.access." + accessLogger}},
			"access": obj{"writer": obj{"output": "kild", "stream": "access"}, "encoder": obj{"format": "json"},
				"include": []string{"http.log.access." + accessLogger}},
		}},
		"apps": apps,
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("render the Caddy config: %w", err)
	}
	return out, nil
}
