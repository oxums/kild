package static

// Deployment previews (D308): every deployment that has a manifest answers on
// its own host, <deployment>--<site>.<ui.forms.domains.base> (Netlify's deploy
// permalinks, one label so the base's wildcard DNS record and certificate
// cover it). Each is a route of its own that names the deployment in
// SiteHeader ("<env>/<res>@<deployment>", which routers set, replacing what a
// client sent), added before rules and gates are filled, so it keeps the
// site's access rules, proxies and pages. kild static-serve serves the
// deployment's manifest from the site's previews and history, with
// X-Robots-Tag: noindex.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// PreviewRoutePrefix starts a preview route's id after the site route's ("<res>:site").
const PreviewRoutePrefix = ":p:"

// SiteLabel is the {site} of a preview host: the first label of the site's
// generated domain, else its name made host-safe.
func SiteLabel(generatedHost, name string) string {
	if l, _, _ := strings.Cut(strings.TrimSpace(generatedHost), "."); l != "" {
		name = l
	}
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// ErrPreviewHost is a host pattern that cannot make a host.
var ErrPreviewHost = errors.New("static.previews.host_pattern must make one DNS label (letters, digits and dashes, at most 63 characters) and contain {deployment}")

// PreviewHost is deployment dep's preview host under base. {site} is
// shortened (never {deployment}) so the label fits 63 characters.
func PreviewHost(pattern, dep, site, base string) (string, error) {
	base = strings.Trim(strings.ToLower(strings.TrimSpace(base)), ".")
	if base == "" {
		return "", errors.New("ui.forms.domains.base is empty, so previews have no domain to go under")
	}
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if !strings.Contains(pattern, "{deployment}") {
		return "", ErrPreviewHost
	}
	id := strings.ToLower(strings.TrimPrefix(dep, domain.PrefixDeployment+"_"))
	label := strings.ReplaceAll(pattern, "{deployment}", id)
	if n := strings.Count(label, "{site}"); n > 0 {
		room := 63 - (len(label) - n*len("{site}"))
		if room < 0 {
			room = 0
		}
		site = strings.TrimRight(site[:min(len(site), room/n)], "-")
		label = strings.Trim(strings.ReplaceAll(label, "{site}", site), "-") // an empty {site} leaves no dangling separator
	}
	if !validLabel(label) {
		return "", ErrPreviewHost
	}
	return label + "." + base, nil
}

func validLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		if c := l[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// PreviewOK reports whether deployment k still has a preview at now: within
// maxAge of its creation (0: no limit).
func PreviewOK(k Kept, maxAge time.Duration, now time.Time) bool {
	if maxAge <= 0 {
		return true
	}
	at, ok := domain.IDTime(k.Deployment)
	if !ok {
		at = k.At
	}
	return now.Sub(at) <= maxAge
}

// PreviewConfig is how a project's previews are made: off (with why and the
// fix), or the pattern, base and lifetime.
type PreviewConfig struct {
	Off     string
	Pattern string
	Base    string
	MaxAge  time.Duration
}

// PreviewConfigFor reads the preview settings of a project.
func (s *Service) PreviewConfigFor(projectID string) PreviewConfig {
	ch := chain(projectID)
	c := PreviewConfig{Pattern: SetPreviewHost.Get(s.Config, ch), MaxAge: SetPreviewMaxAge.Get(s.Config, ch),
		Base: strings.Trim(strings.TrimSpace(config.UIDomainsBase.Get(s.Config, ch)), ".")}
	switch {
	case !SetPreviews.Get(s.Config, ch):
		c.Off = "Deployment previews are off (static.previews.enabled). Turn them on: kild config set static.previews.enabled true"
	case c.Base == "":
		c.Off = "Previews need a generated-domain base, and ui.forms.domains.base is empty. Set it (kild config set ui.forms.domains.base apps.example.com) and point a wildcard DNS record for it at this server."
	default:
		if _, err := PreviewHost(c.Pattern, domain.PrefixDeployment+"_x", "site", c.Base); err != nil {
			c.Off = "Previews have no host: " + err.Error() + ". Fix it, e.g. kild config set static.previews.host_pattern '{deployment}--{site}'"
		}
	}
	return c
}

// URL is deployment k's preview URL ("" when it has none).
func (c PreviewConfig) URL(k Kept, site string, now time.Time) string {
	if c.Off != "" || !PreviewOK(k, c.MaxAge, now) {
		return ""
	}
	h, err := PreviewHost(c.Pattern, k.Deployment, site, c.Base)
	if err != nil {
		return ""
	}
	return "https://" + h
}

// PreviewRoutes adds a route per preview of every routed static site
// (core/router/edge.PreviewRoutes, before rules and gates are filled):
// kild static-serve on the preview's host. Hosts something else routes
// are left to it. Two small file reads per site, no query.
func (s *Service) PreviewRoutes(_ context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta, _ map[string][]*ingressv1.Endpoint) {
	taken := map[string]bool{}
	for _, t := range tables {
		for _, r := range t.HttpRoutes {
			for _, h := range r.Hosts {
				taken[strings.ToLower(h)] = true
			}
		}
	}
	now, addr := s.Now(), SetServeAddr.Get(s.Config, config.Instance)
	cfgs := map[string]PreviewConfig{}
	for _, t := range tables {
		for _, src := range t.HttpRoutes { // the slice is read once: routes added below are not visited
			res, ok := strings.CutSuffix(src.Id, ":site")
			m, known := meta[res]
			if !ok || !known || src.ResourceId != res {
				continue
			}
			c, ok := cfgs[m.ProjectID]
			if !ok {
				c = s.PreviewConfigFor(m.ProjectID)
				cfgs[m.ProjectID] = c
			}
			if c.Off != "" {
				continue
			}
			list, err := s.Blobs.Previews(m.EnvironmentID, res)
			if err != nil {
				s.Log.Warn("static sites: previews left out of the routes", "site", res, "err", err)
				continue
			}
			site := SiteLabel(src.DnsTarget, m.Name)
			for _, k := range list {
				u := c.URL(k, site, now)
				host := strings.TrimPrefix(u, "https://")
				if u == "" || taken[host] {
					continue
				}
				taken[host] = true
				// kild static-serve itself, not the site route's endpoints: a site whose first
				// deployment waits for approval has none yet, and its preview still answers.
				ep := &ingressv1.Endpoint{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1, DeploymentId: k.Deployment}
				t.HttpRoutes = append(t.HttpRoutes, &ingressv1.HttpRoute{Id: src.Id + PreviewRoutePrefix + k.Deployment, Hosts: []string{host}, ResourceId: res,
					Endpoints: []*ingressv1.Endpoint{ep}, TimeoutMs: src.TimeoutMs, DnsTarget: host,
					RequestHeaders:  map[string]string{SiteHeader: m.EnvironmentID + "/" + res + "@" + k.Deployment},
					ResponseHeaders: map[string]string{"X-Robots-Tag": "noindex"}})
			}
		}
	}
}
