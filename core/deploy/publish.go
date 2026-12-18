package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Publishing (D126): where Kild makes new generated names, and so how they
// are published. A publisher is the router (names under
// ui.forms.domains.base, served by it with its own certificates), an n/cf
// with a wildcard (names under the wildcard, through Cloudflare Tunnel) or an
// n/ts (names on the tailnet, each a Tailscale Service). The choice is made
// when a name is made (a domain's or a sandbox port's via, defaulting to
// net.publish.via or net.publish.sandbox_ports); where a name is served
// follows from its host alone: claimRoutes hands every host one label under
// an exposure's base to that exposure, after every route builder, so
// services, functions and sandbox ports are published the same way.

// PublishRouter is the router as a publisher.
const PublishRouter = "router"

var (
	SetPublishVia = config.NewString("net.publish.via", PublishRouter, config.ClientVisible(), config.In(config.ScopeWorkspace), config.GroupOf("Networking"),
		config.Desc("Publish new names through", "Where Generate makes a new domain unless you pick another: router (this server's router, names under ui.forms.domains.base), "+
			"an n/cf instance id (names under its wildcard, through Cloudflare Tunnel) or an n/ts instance id (names on your tailnet, as Tailscale Services). "+
			"Set it in Settings › Networking › Publishing, which checks the choice first."))
	SetPublishSandbox = config.NewString("net.publish.sandbox_ports", "", config.ClientVisible(), config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), config.GroupOf("Networking"),
		config.Desc("Publish sandbox ports through", "Where a sandbox's exposed ports get their names unless the port picks another: router, an n/cf instance id or an n/ts instance id. Empty: as net.publish.via. "+
			"Set it per project or environment, e.g. internal tools on the tailnet."))
	SetExposureOnly = config.NewBool("net.publish.exposure_only", true, config.GroupOf("Networking"),
		config.Desc("Tunnel names only through the tunnel", "Names published through Cloudflare Tunnel or Tailscale answer only connections from the tunnel (net.publish.exposure_sources), "+
			"never a request sent straight to this server's router with a forged Host, which would skip Cloudflare Access or tailnet access controls. The router answers those with 421."))
	SetExposureSources = config.NewString("net.publish.exposure_sources", "127.0.0.1/32, ::1/128", config.GroupOf("Networking"), config.IsAdvanced(),
		config.Desc("Where tunnels connect from", "Addresses (CIDR, separated by commas) cloudflared and tailscaled connect to the router from. "+
			"Add the address of a cloudflared you run on another machine (n/cf Connector: external), e.g. kild config set net.publish.exposure_sources \"127.0.0.1/32, ::1/128, 10.0.0.5/32\"."))
	SetPublishCheckTimeout = config.NewDuration("net.publish.check_timeout", 20*time.Second, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 300_000),
		config.Desc("Publishing check timeout", "How long Check in Settings › Networking › Publishing may take (it asks Cloudflare or Tailscale)."))
	SetPublishCapsTimeout = config.NewDuration("net.publish.capabilities_timeout", 2*time.Second, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 60_000),
		config.Desc("Tunnel name lookup timeout", "How long a route sync waits for an n/ts to say its tailnet's name. On a timeout the last known name is used."))
)

// Publisher is one place new generated names can be made.
type Publisher struct {
	Via       string `json:"via" doc:"router, or the exposure instance id."`
	Kind      string `json:"kind" enum:"router,cf,ts"`
	Name      string `json:"name"`
	Component string `json:"component,omitempty" doc:"n/cf or n/ts; empty for the router."`
	Enabled   bool   `json:"enabled"`
	Base      string `json:"base" doc:"New names are <label>.<base>. Empty: it can't make names now (see why)."`
	Wildcard  string `json:"wildcard,omitempty" doc:"n/cf: its wildcard, like *.apps.example.com."`
	Why       string `json:"why,omitempty" doc:"Why it can't make names now and how to fix it."`
}

// publishState is what the engine remembers between route syncs.
type publishState struct {
	mu        sync.Mutex
	tsBase    map[string]string   // n/ts instance → its tailnet's MagicDNS name, last known
	ruleHosts map[string][]string // isolate function resource id → hosts whose router rules route to it
}

// PublishKind is the kind of publisher an instance is ("" when it is none).
func PublishKind(ci *domain.ComponentInstance) string {
	switch {
	case ci == nil:
		return ""
	case ci.Component == "n/cf":
		return "cf"
	case ci.Component == "n/ts":
		return "ts"
	}
	return ""
}

// CFWildcardBase is an n/cf instance's wildcard base ("apps.example.com" for
// "*.apps.example.com" or "apps.example.com"), "" when it has none.
func CFWildcardBase(ci *domain.ComponentInstance) string {
	var c struct {
		Wildcard string `json:"wildcard"`
	}
	if ci == nil || json.Unmarshal(ci.Config, &c) != nil {
		return ""
	}
	return normalBase(c.Wildcard)
}

func normalBase(w string) string {
	return strings.Trim(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(w)), "*."), ".")
}

// tsBase is an n/ts instance's tailnet name: its tailnetDomain setting, else
// what it reported (Capabilities.host_suffixes), else the last known one.
func (e *Engine) tsBase(ctx context.Context, ci *domain.ComponentInstance) string {
	var c struct {
		TailnetDomain string `json:"tailnetDomain"`
	}
	if json.Unmarshal(ci.Config, &c) == nil && normalBase(c.TailnetDomain) != "" {
		return normalBase(c.TailnetDomain)
	}
	e.pub.mu.Lock()
	last := e.pub.tsBase[ci.ID]
	e.pub.mu.Unlock()
	in, err := e.comps.Ingress(ci.ID)
	if err != nil {
		return last
	}
	cctx, cancel := context.WithTimeout(ctx, SetPublishCapsTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	res, err := in.GetCapabilities(cctx, connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
	if err != nil || len(res.Msg.GetCapabilities().GetHostSuffixes()) == 0 {
		return last // keep claiming with the last known name: hosts must not flap back to the router
	}
	b := normalBase(res.Msg.GetCapabilities().GetHostSuffixes()[0])
	e.pub.mu.Lock()
	if e.pub.tsBase == nil {
		e.pub.tsBase = map[string]string{}
	}
	e.pub.tsBase[ci.ID] = b
	e.pub.mu.Unlock()
	return b
}

// publisher describes one instance as a publisher.
func (e *Engine) publisher(ctx context.Context, ci *domain.ComponentInstance) Publisher {
	p := Publisher{Via: ci.ID, Kind: PublishKind(ci), Name: ci.Name, Component: ci.Component, Enabled: ci.Enabled}
	switch {
	case !ci.Enabled:
		p.Why = fmt.Sprintf("%s %s is disabled, so it can't publish new names. Enable it in Settings › Components, or publish through another.", ci.Component, ci.Name)
	case p.Kind == "cf":
		p.Base = CFWildcardBase(ci)
		if p.Base != "" {
			p.Wildcard = "*." + p.Base
		} else {
			p.Why = fmt.Sprintf("n/cf %s has no wildcard, so every name would need its own DNS record (a Free zone holds 200). "+
				"Set one in Settings › Networking › Publishing (like *.apps.example.com): then new names need no Cloudflare call at all.", ci.Name)
		}
	case p.Kind == "ts":
		p.Base = e.tsBase(ctx, ci)
		if p.Base == "" {
			p.Why = fmt.Sprintf("n/ts %s doesn't know the tailnet's name yet: check that Tailscale runs on this host (tailscale status), or set its Tailnet DNS name in Settings › Components.", ci.Name)
		}
	}
	return p
}

// Publishers is the router and every exposure, with the base each makes names under.
func (e *Engine) Publishers(ctx context.Context, chain config.Chain) ([]Publisher, error) {
	insts, err := e.comps.Instances(ctx, KindIngress)
	if err != nil {
		return nil, err
	}
	r := Publisher{Via: PublishRouter, Kind: PublishRouter, Name: "Router", Enabled: true, Base: normalBase(config.UIDomainsBase.Get(e.cfg, chain))}
	if r.Base == "" {
		r.Why = "ui.forms.domains.base is empty, so the router has no base for new names. Set it in Settings › Networking (kild config set ui.forms.domains.base apps.example.com) and point a wildcard DNS record for it at this server."
	}
	out := []Publisher{r}
	for _, ci := range insts {
		if PublishKind(ci) != "" {
			out = append(out, e.publisher(ctx, ci))
		}
	}
	return out, nil
}

// PublishTarget resolves via ("" or "router" or an instance id) to its
// publisher, or a problem saying why it can't make names.
func (e *Engine) PublishTarget(ctx context.Context, chain config.Chain, via string) (Publisher, error) {
	via = strings.TrimSpace(via)
	if via == "" {
		via = PublishRouter
	}
	list, err := e.Publishers(ctx, chain)
	if err != nil {
		return Publisher{}, err
	}
	for _, p := range list {
		if p.Via == via {
			if p.Base == "" {
				return p, &PublishError{Code: "publish_unavailable", Msg: p.Why}
			}
			return p, nil
		}
	}
	return Publisher{}, &PublishError{Code: "publish_via_missing", Msg: fmt.Sprintf("%q is neither router nor an n/cf or n/ts instance (it may have been deleted), so new names can't be made there. "+
		"Pick another in Settings › Networking › Publishing, or set it back: kild config set net.publish.via router", via)}
}

// PublishError says why a publisher can't make a name.
type PublishError struct{ Code, Msg string }

func (e *PublishError) Error() string { return e.Msg }

// DefaultVia is the publisher setting for a surface: "sandbox_ports" reads
// net.publish.sandbox_ports first; anything else net.publish.via.
func DefaultVia(cfg *config.Resolver, chain config.Chain, surface string) string {
	if surface == "sandbox_ports" {
		if v := strings.TrimSpace(SetPublishSandbox.Get(cfg, chain)); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(SetPublishVia.Get(cfg, chain)); v != "" {
		return v
	}
	return PublishRouter
}

// claims are the exposure bases of enabled instances: base → exposure id.
func (e *Engine) claims(ctx context.Context, insts []*domain.ComponentInstance) map[string]string {
	out := map[string]string{}
	for _, ci := range insts {
		if !ci.Enabled {
			continue
		}
		b := ""
		switch PublishKind(ci) {
		case "cf":
			b = CFWildcardBase(ci)
		case "ts":
			b = e.tsBase(ctx, ci)
		}
		if b != "" && !internalSuffix(b) {
			if _, dup := out[b]; !dup { // two exposures on one base: the first keeps it
				out[b] = ci.ID
			}
		}
	}
	return out
}

func internalSuffix(h string) bool {
	for _, s := range []string{"localhost", "internal", "local", "lan", "home.arpa", "test", "invalid"} {
		if h == s || strings.HasSuffix(h, "."+s) {
			return true
		}
	}
	return false
}

// claimOf is the exposure that claims host: exactly one label under a base.
func claimOf(host string, claims map[string]string) string {
	host = strings.ToLower(host)
	label, rest, ok := strings.Cut(host, ".")
	if !ok || label == "" || label == "*" {
		return ""
	}
	return claims[rest]
}

// claimRoutes moves hosts that sit one label under an exposure's base off
// the router's own (TLS) route onto an exposure route, so a generated host
// follows where its DNS points: services, functions and sandbox ports alike.
// The clone keeps rules, pages, endpoints and the function header; it runs
// after every route builder, between SandboxRoutes and exposeRoutes.
func claimRoutes(tables map[string]*ingressv1.RouteSnapshot, exposures map[string]bool, claims map[string]string) {
	if len(claims) == 0 {
		return
	}
	for id, t := range tables {
		if exposures[id] {
			continue
		}
		var add []*ingressv1.HttpRoute
		keep := t.HttpRoutes[:0]
		for _, r := range t.HttpRoutes {
			if r.Exposure != "" {
				keep = append(keep, r)
				continue
			}
			moved := map[string][]string{}
			var vias, rest []string
			for _, h := range r.Hosts {
				if via := claimOf(h, claims); via != "" && exposures[via] {
					if moved[via] == nil {
						vias = append(vias, via)
					}
					moved[via] = append(moved[via], strings.ToLower(h))
					continue
				}
				rest = append(rest, h)
			}
		vialoop:
			for _, via := range vias {
				// The resource's tunnel domains on the same port already have this route (addTunnelRoutes, addFunctionRoutes): join it.
				for _, o := range t.HttpRoutes {
					if o.Id == r.Id+":x:"+via && o.Exposure == via {
						for _, h := range moved[via] {
							if !slices.Contains(o.Hosts, h) {
								o.Hosts = append(o.Hosts, h)
							}
						}
						continue vialoop
					}
				}
				c := proto.Clone(r).(*ingressv1.HttpRoute)
				c.Id, c.Hosts, c.Exposure, c.DnsTarget = r.Id+":x:"+via, moved[via], via, ""
				c.Tls = &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}
				add = append(add, c)
			}
			if len(rest) > 0 {
				r.Hosts = rest
				keep = append(keep, r)
			}
		}
		t.HttpRoutes = append(keep, add...)
	}
}

// ExposureGuardID is the rule that keeps exposure routes to the exposure.
const ExposureGuardID = "kild-exposure-only"

// guardExposureRoutes puts the exposure-only rule first on every route that
// carries an exposure (net.publish.exposure_only): a request that reaches the
// router's plain-HTTP port from anywhere but the exposures' addresses gets
// 421, so a forged Host can't skip Cloudflare Access or the tailnet.
func (e *Engine) guardExposureRoutes(tables map[string]*ingressv1.RouteSnapshot, exposures map[string]bool) {
	if !SetExposureOnly.Get(e.cfg, config.Instance) {
		return
	}
	var cidrs []string
	for s := range strings.SplitSeq(SetExposureSources.Get(e.cfg, config.Instance), ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(router.NormalizeCIDR(s)); err == nil {
			cidrs = append(cidrs, p.String())
		} else {
			e.log.Warn("net.publish.exposure_sources: not an address or CIDR, left out", "value", s)
		}
	}
	if len(cidrs) == 0 {
		e.log.Warn("net.publish.exposure_sources is empty: exposure routes are not guarded; set it, or turn net.publish.exposure_only off on purpose")
		return
	}
	for id, t := range tables {
		if exposures[id] {
			continue
		}
		for _, r := range t.HttpRoutes {
			if r.Exposure == "" {
				continue
			}
			host := ""
			if len(r.Hosts) > 0 {
				host = r.Hosts[0]
			}
			guard := router.Rule{ID: ExposureGuardID, Name: "Only through the tunnel",
				When: &router.Cond{Not: true, Field: "ip", Op: "cidr", Values: cidrs},
				Then: router.Action{Type: "block", Status: 421, Body: "Kild: " + host + " is published through " + r.Exposure + " (Cloudflare Tunnel or Tailscale); this server's router does not serve it directly. " +
					"Open https://" + host + " instead. If your tunnel connector runs on another machine, add its address to net.publish.exposure_sources.\n"}}
			var rs []router.Rule
			if r.RulesJson != "" {
				if err := json.Unmarshal([]byte(r.RulesJson), &rs); err != nil {
					rs = nil // unreadable rules are refused by the router anyway; the guard still goes on
				}
			}
			if len(rs) > 0 && rs[0].ID == ExposureGuardID {
				continue
			}
			raw, _ := json.Marshal(append([]router.Rule{guard}, rs...))
			r.RulesJson = string(raw)
		}
	}
}
