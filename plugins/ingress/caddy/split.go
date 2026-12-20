package caddy

import (
	"math/rand/v2"
	"net/http"
	"sort"

	caddyv2 "github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/ingress/internal/split"
)

// The release split (D196). A route with HttpRoute.split proxies through a
// subroute: kild_split (this handler) names the group for the request in
// the splitVar variable, then one reverse_proxy per group, matched on that
// variable, sends it to that group's endpoints only. So a group's share
// never depends on its replica count, unlike weighted_round_robin over
// every endpoint (caddyserver.com/docs/caddyfile/directives/reverse_proxy).

const splitVar = "kild_split" // the group (deployment id) the request goes to

func init() { caddyv2.RegisterModule(splitHandler{}) }

// splitHandler is the http.handlers.kild_split module.
type splitHandler struct {
	Split splitJSON `json:"split"`
	Live  []string  `json:"live,omitempty"` // groups with endpoints that take new requests
	Path  string    `json:"path,omitempty"` // the route's prefix: the cookie's path

	s    *ingressv1.Split
	live map[string]bool
}

// splitJSON carries a Split in Caddy's JSON config (protobuf types have no
// stable encoding/json form).
type splitJSON struct {
	Groups      []groupJSON `json:"groups"`
	Cookie      string      `json:"cookie,omitempty"`
	MaxAge      uint32      `json:"max_age,omitempty"`
	Header      string      `json:"header,omitempty"`
	HeaderValue string      `json:"header_value,omitempty"`
	HeaderGroup string      `json:"header_group,omitempty"`
}

type groupJSON struct {
	ID       string `json:"id"`
	Permille uint32 `json:"permille"`
}

func (splitHandler) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "http.handlers.kild_split", New: func() caddyv2.Module { return new(splitHandler) }}
}

func (h *splitHandler) Provision(caddyv2.Context) error {
	h.s = h.Split.proto()
	h.live = map[string]bool{}
	for _, id := range h.Live {
		h.live[id] = true
	}
	return nil
}

func (h *splitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	var header, cookie string
	if hd := h.s.GetHeader(); hd != nil {
		header = r.Header.Get(hd.GetName())
	}
	if st := h.s.GetSticky(); st != nil {
		if c, err := r.Cookie(st.GetCookie()); err == nil {
			cookie = c.Value
		}
	}
	ch := split.Pick(h.s, func(dep string) bool { return h.live[dep] }, header, cookie, rand.IntN(1000)) //nolint:gosec // a traffic draw, not a secret
	if ch.Group != "" {
		caddyhttp.SetVar(r.Context(), splitVar, ch.Group)
	}
	if ch.SetCookie {
		http.SetCookie(w, split.Cookie(h.s, ch.Group, h.Path))
	}
	return next.ServeHTTP(w, r)
}

func (s splitJSON) proto() *ingressv1.Split {
	out := &ingressv1.Split{}
	for _, g := range s.Groups {
		out.Groups = append(out.Groups, &ingressv1.SplitGroup{DeploymentId: g.ID, Permille: g.Permille})
	}
	if s.Cookie != "" {
		out.Sticky = &ingressv1.SplitSticky{Cookie: s.Cookie, MaxAgeS: s.MaxAge}
	}
	if s.Header != "" {
		out.Header = &ingressv1.SplitHeader{Name: s.Header, Value: s.HeaderValue, DeploymentId: s.HeaderGroup}
	}
	return out
}

func jsonSplit(s *ingressv1.Split) splitJSON {
	out := splitJSON{Cookie: s.GetSticky().GetCookie(), MaxAge: s.GetSticky().GetMaxAgeS(),
		Header: s.GetHeader().GetName(), HeaderValue: s.GetHeader().GetValue(), HeaderGroup: s.GetHeader().GetDeploymentId()}
	for _, g := range s.GetGroups() {
		out.Groups = append(out.Groups, groupJSON{ID: g.GetDeploymentId(), Permille: g.GetPermille()})
	}
	return out
}

// splitUpstream is upstream for a route with a split: the kild_split
// handler, one proxy per group with live endpoints, and the plain upstream
// of every live endpoint when no group matched (no group has endpoints).
func (c *Config) splitUpstream(rt *ingressv1.HttpRoute, eps []*ingressv1.Endpoint) obj {
	if len(rt.GetSplit().GetGroups()) == 0 || len(split.Validate(rt.GetSplit())) > 0 { // invalid splits are reported by Validate and left out
		return c.upstream(rt, eps, nil)
	}
	groups := split.Groups(rt.Split, rt.Endpoints)
	var live []string
	for dep, g := range groups {
		if len(g) > 0 {
			live = append(live, dep)
		}
	}
	sort.Strings(live)
	routes := []any{obj{"handle": []any{obj{"handler": "kild_split", "split": jsonSplit(rt.Split), "live": live, "path": rt.PathPrefix}}}}
	for _, dep := range live {
		routes = append(routes, obj{"match": []any{obj{"vars": obj{splitVar: []string{dep}}}},
			"handle": []any{c.upstream(rt, groups[dep], nil)}, "terminal": true})
	}
	return obj{"handler": "subroute", "routes": append(routes, obj{"handle": []any{c.upstream(rt, eps, nil)}})}
}

var (
	_ caddyv2.Provisioner         = (*splitHandler)(nil)
	_ caddyhttp.MiddlewareHandler = (*splitHandler)(nil)
)
