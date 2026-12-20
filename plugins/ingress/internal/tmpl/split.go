package tmpl

import (
	"math/rand/v2"
	"net/http"
	"strconv"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/ingress/internal/split"
)

// The release split (D196, HttpRoute.split) on the template routers. Each
// group with live endpoints is rendered as its own upstream (nginx), cluster
// (Envoy) or service (Traefik), named <route Name>_g<i>.
//
// n/nginx and n/envoy pick the group in the decision service: a route with
// a split asks it (Auth), which runs split.Pick, the same code n/caddy runs,
// and answers the group's upstream in X-Kild-Upstream and the sticky cookie
// as a response header. So the tester header at a share of 0 and a cookie
// naming a group that is gone mean the same on every router, which
// split_clients and weighted_clusters cannot say without a second
// implementation per config language. The hop is the one rules already
// take, and only while a release runs. n/traefik cannot pick a service from
// ForwardAuth, so it renders the split natively: a weighted service with
// Traefik's sticky cookie, and a router on the tester header above it
// (doc.traefik.io/traefik/routing/services/#weighted-round-robin-service).

// Split is a route's split in the model.
type Split struct {
	Groups      []Group // groups with live upstreams, in the split's order
	Cookie      string  // sticky: the cookie's name; "": not sticky
	MaxAge      int     // seconds; 0: a session cookie
	Header      string  // the tester header; "": none
	HeaderValue string
	HeaderGroup string // the Name of the group the header selects ("" when it has no live upstreams)
}

// Group is one deployment of a split.
type Group struct {
	Name       string // <route Name>_g<i>: an identifier in any config
	Deployment string
	Permille   int // share of new requests, 0 to 1000
	Upstreams  []Upstream
}

// Drawn are the groups with a share above 0 (Traefik's weighted service).
func (s *Split) Drawn() []Group {
	var out []Group
	for _, g := range s.Groups {
		if g.Permille > 0 {
			out = append(out, g)
		}
	}
	return out
}

func (s *Split) group(dep string) *Group {
	for i := range s.Groups {
		if s.Groups[i].Deployment == dep {
			return &s.Groups[i]
		}
	}
	return nil
}

// splitOf builds a route's split, or nil: none, invalid (Check reports it)
// or no group with live endpoints (the route serves as without a split).
func splitOf(rt *ingressv1.HttpRoute, name string) *Split {
	sp := rt.GetSplit()
	if len(sp.GetGroups()) == 0 || len(split.Validate(sp)) > 0 {
		return nil
	}
	byDep := split.Groups(sp, rt.Endpoints)
	out := &Split{Cookie: sp.GetSticky().GetCookie(), MaxAge: int(sp.GetSticky().GetMaxAgeS()), Header: sp.GetHeader().GetName(), HeaderValue: sp.GetHeader().GetValue()}
	for i, g := range sp.GetGroups() {
		ups := upstreams(byDep[g.GetDeploymentId()])
		if len(ups) == 0 {
			continue
		}
		gr := Group{Name: name + "_g" + strconv.Itoa(i), Deployment: g.GetDeploymentId(), Permille: int(g.GetPermille()), Upstreams: ups}
		if g.GetDeploymentId() == sp.GetHeader().GetDeploymentId() {
			out.HeaderGroup = gr.Name
		}
		out.Groups = append(out.Groups, gr)
	}
	if len(out.Drawn()) == 0 {
		return nil
	}
	return out
}

// pickSplit is the decision service's choice for a route with a split: the
// upstream to use and, when sticky, the Set-Cookie value ("" for none).
func pickSplit(rt *ingressv1.HttpRoute, s *Split, r *http.Request) (upstream, setCookie string) {
	sp := rt.GetSplit()
	var header, cookie string
	if h := sp.GetHeader(); h != nil {
		header = r.Header.Get(h.GetName())
	}
	if st := sp.GetSticky(); st != nil {
		if c, err := r.Cookie(st.GetCookie()); err == nil {
			cookie = c.Value
		}
	}
	ch := split.Pick(sp, func(dep string) bool { return s.group(dep) != nil }, header, cookie, rand.IntN(1000)) //nolint:gosec // a traffic draw, not a secret
	g := s.group(ch.Group)
	if g == nil {
		return "", ""
	}
	if ch.SetCookie {
		setCookie = split.Cookie(sp, ch.Group, rt.PathPrefix).String()
	}
	return g.Name, setCookie
}

// SplitTable is a table with a release split, for the routers' render tests.
func SplitTable(permille uint32) *ingressv1.RouteSnapshot {
	ep := func(addr, dep string) *ingressv1.Endpoint {
		return &ingressv1.Endpoint{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1, DeploymentId: dep}
	}
	return &ingressv1.RouteSnapshot{Generation: 3, HttpRoutes: []*ingressv1.HttpRoute{{
		Id: "web:80", Hosts: []string{"app.example.com"}, PathPrefix: "/", Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF},
		Endpoints: []*ingressv1.Endpoint{ep("10.0.3.7:8080", "dep_old"), ep("10.0.3.8:8080", "dep_old"), ep("10.0.3.9:8080", "dep_new")},
		Split: &ingressv1.Split{Groups: []*ingressv1.SplitGroup{{DeploymentId: "dep_old", Permille: 1000 - permille}, {DeploymentId: "dep_new", Permille: permille}},
			Sticky: &ingressv1.SplitSticky{Cookie: "kild_release", MaxAgeS: 3600},
			Header: &ingressv1.SplitHeader{Name: "X-Kild-Preview", Value: "tester-value-1", DeploymentId: "dep_new"}},
	}}}
}
