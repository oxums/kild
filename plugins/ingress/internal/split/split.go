// Package split is the release split (D196, HttpRoute.split) every router
// shares: the checks Validate runs and the choice a router makes for one
// request. A router picks the group (a deployment) first and an endpoint of
// that group second, so replica counts never skew the share (Argo Rollouts'
// traffic routing, argo-rollouts.readthedocs.io/en/stable/features/canary/).
package split

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// MaxGroups is the most groups a split may name: a release has two (stable
// and the new version); the room above is for a later multi-version split.
const MaxGroups = 8

// MaxCookieAge is the longest sticky cookie a split may ask for (a year).
const MaxCookieAge = 365 * 24 * 3600

// Problem is one invalid field, at a JSON pointer below the route.
type Problem struct {
	Path, Code, Message string
}

// Validate checks a route's split. Paths start with "/split".
func Validate(s *ingressv1.Split) []Problem {
	if s == nil {
		return nil
	}
	var out []Problem
	bad := func(path, code, format string, a ...any) {
		out = append(out, Problem{Path: "/split" + path, Code: code, Message: fmt.Sprintf(format, a...)})
	}
	gs := s.GetGroups()
	if len(gs) == 0 {
		bad("/groups", "required", "a split needs at least one group")
	}
	if len(gs) > MaxGroups {
		bad("/groups", "range", "a split names at most %d groups, got %d", MaxGroups, len(gs))
	}
	seen := map[string]bool{}
	total := 0
	for i, g := range gs {
		p := "/groups/" + strconv.Itoa(i)
		switch {
		case g.GetDeploymentId() == "":
			bad(p+"/deploymentId", "required", "each group names a deployment")
		case seen[g.GetDeploymentId()]:
			bad(p+"/deploymentId", "duplicate", "deployment %s is in two groups", g.GetDeploymentId())
		case !token(g.GetDeploymentId()):
			bad(p+"/deploymentId", "format", "a deployment id is letters, digits, - and _ only")
		}
		seen[g.GetDeploymentId()] = true
		if g.GetPermille() > 1000 {
			bad(p+"/permille", "range", "a share is 0 to 1000 permille, got %d", g.GetPermille())
		}
		total += int(g.GetPermille())
	}
	if len(gs) > 0 && total != 1000 {
		bad("/groups", "sum", "the shares add up to %d permille; they must add up to 1000", total)
	}
	if st := s.GetSticky(); st != nil {
		if !token(st.GetCookie()) {
			bad("/sticky/cookie", "format", "a cookie name is letters, digits, - and _ only (1 to 64), got %q", st.GetCookie())
		}
		if st.GetMaxAgeS() > MaxCookieAge {
			bad("/sticky/maxAgeS", "range", "the cookie lasts at most a year (%d s)", MaxCookieAge)
		}
	}
	if h := s.GetHeader(); h != nil {
		if !token(h.GetName()) {
			bad("/header/name", "format", "a header name is letters, digits, - and _ only (1 to 64), got %q", h.GetName())
		}
		if v := h.GetValue(); v == "" || len(v) > 256 || strings.ContainsFunc(v, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
			bad("/header/value", "format", "the tester header's value is 1 to 256 visible ASCII characters with no spaces")
		}
		if !seen[h.GetDeploymentId()] {
			bad("/header/deploymentId", "unknown", "the tester header selects deployment %q, which is in no group", h.GetDeploymentId())
		}
	}
	return out
}

// token: what a cookie, header and deployment id may hold here (a subset
// of RFC 9110's token that no config language needs to quote).
func token(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// Choice is where one request goes.
type Choice struct {
	Group string // the deployment; "": no group has live endpoints, serve as without a split
	// SetCookie: answer with Cookie(s, Group) (sticky, and the request's
	// cookie did not already name the group it got).
	SetCookie bool
}

// Pick chooses the group for a request: the tester header (any share,
// even 0, while its group has live endpoints), then the sticky cookie
// (a group with a share above 0 and live endpoints), then a draw by share
// among the groups with live endpoints. roll is uniform in [0, 1000).
// A cookie or header naming no such group is ignored; the cookie is then
// set again to the group drawn (TestStickyUnknownGroup).
func Pick(s *ingressv1.Split, live func(dep string) bool, header, cookie string, roll int) Choice {
	gs := s.GetGroups()
	share := func(dep string) (uint32, bool) {
		for _, g := range gs {
			if g.GetDeploymentId() == dep {
				return g.GetPermille(), true
			}
		}
		return 0, false
	}
	if h := s.GetHeader(); h != nil && h.GetValue() != "" && header == h.GetValue() {
		if _, ok := share(h.GetDeploymentId()); ok && live(h.GetDeploymentId()) {
			return Choice{Group: h.GetDeploymentId()}
		}
	}
	sticky := s.GetSticky() != nil
	if sticky && cookie != "" {
		if p, ok := share(cookie); ok && p > 0 && live(cookie) {
			return Choice{Group: cookie}
		}
	}
	total := 0
	for _, g := range gs {
		if g.GetPermille() > 0 && live(g.GetDeploymentId()) {
			total += int(g.GetPermille())
		}
	}
	if total == 0 {
		return Choice{}
	}
	at := min(max(roll, 0), 999) * total / 1000
	for _, g := range gs {
		if g.GetPermille() == 0 || !live(g.GetDeploymentId()) {
			continue
		}
		if at < int(g.GetPermille()) {
			return Choice{Group: g.GetDeploymentId(), SetCookie: sticky && cookie != g.GetDeploymentId()}
		}
		at -= int(g.GetPermille())
	}
	return Choice{} // unreachable: at < total
}

// Cookie is the sticky cookie naming group, scoped to the route's path.
func Cookie(s *ingressv1.Split, group, path string) *http.Cookie {
	st := s.GetSticky()
	c := &http.Cookie{Name: st.GetCookie(), Value: group, Path: "/" + strings.Trim(path, "/"), HttpOnly: true, SameSite: http.SameSiteLaxMode}
	if st.GetMaxAgeS() > 0 {
		c.MaxAge = int(st.GetMaxAgeS())
	}
	return c
}

// Groups maps each deployment of the split to its endpoints that may take
// new requests (active or the activator; draining ones only when the
// group has nothing else), in the route's order.
func Groups(s *ingressv1.Split, eps []*ingressv1.Endpoint) map[string][]*ingressv1.Endpoint {
	out := map[string][]*ingressv1.Endpoint{}
	draining := map[string][]*ingressv1.Endpoint{}
	for _, g := range s.GetGroups() {
		out[g.GetDeploymentId()] = nil
	}
	for _, e := range eps {
		if _, ok := out[e.GetDeploymentId()]; !ok {
			continue
		}
		switch e.GetState() {
		case ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR:
			out[e.GetDeploymentId()] = append(out[e.GetDeploymentId()], e)
		case ingressv1.EndpointState_ENDPOINT_STATE_DRAINING:
			draining[e.GetDeploymentId()] = append(draining[e.GetDeploymentId()], e)
		}
	}
	for dep, eps := range out {
		if len(eps) == 0 {
			out[dep] = draining[dep]
		}
	}
	return out
}
