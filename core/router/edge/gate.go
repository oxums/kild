package edge

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The edge gate's settings (D197, D198, D200). The rate settings that size
// the router's shared state (max keys, max delayed) are instance-wide; the
// rest follow the router.* chain.
var (
	FlagGate = flags.Define("gate", true, flags.Beta, "Edge gate",
		"Rate limits, challenges and firewall presets in router rules (rate_limit and challenge actions, country conditions, the /.kild reserved path). Off: such rules are refused when staged and left out of the route tables.")

	SetReservedPath = config.NewString("router.reserved_path", router.DefaultReserved,
		config.Desc("Reserved path", "The path prefix Kild's own pages (the challenge page, later sign-in) use on every host with gate rules. Requests under it go to Kild before any rule; pick one no app uses."),
		config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Challenge"))
	SetRateMaxKeys = config.NewInt("gate.rate.max_keys", 100_000,
		config.Desc("Rate limit keys per router", "How many clients (or header values) a router tracks for rate limits at once. Past it, new clients pass and are counted, so an attack cannot exhaust the router's memory."),
		config.Range(1000, 10_000_000), config.In(config.ScopeInstance), config.IsAdvanced())
	SetRateIPv6Prefix = config.NewInt("gate.rate.ipv6_prefix", 64,
		config.Desc("IPv6 grouping", "IPv6 clients are rate limited per network of this prefix length (one /64 is usually one household or machine)."),
		config.Range(32, 128), scopes, config.IsAdvanced())
	SetRateMaxDelay = config.NewDuration("gate.rate.max_delay", 2*time.Second,
		config.Desc("Slow down: longest wait", "The longest a request over a \"Slow down\" rate limit is held before it carries on; past it, it gets 429."),
		config.UnitOf("ms"), config.Range(0, 30_000), scopes, config.IsAdvanced())
	SetRateMaxDelayed = config.NewInt("gate.rate.max_delayed", 256,
		config.Desc("Slow down: requests held at once", "How many requests a router holds for \"Slow down\" rate limits at the same time; more get 429."),
		config.Range(0, 100_000), config.In(config.ScopeInstance), config.IsAdvanced())
	SetClearance = config.NewDuration("challenge.clearance", 12*time.Hour,
		config.Desc("Challenge clearance", "How long a visitor who passed a challenge is let through, unless the rule sets its own."),
		config.UnitOf("ms"), config.Range(60_000, 30*86_400_000), scopes, config.GroupOf("Challenge"))
	SetBodyMax = config.NewInt("router.body.max_bytes", 0,
		config.Desc("Request body limit", "The largest request body a service accepts at the router (413 past it), unless the service sets its own. n/caddy and n/nginx enforce it; n/traefik and n/envoy do not yet."),
		config.UnitOf("B"), config.Range(0, 1<<40), config.ZeroMeans("No limit of Kild's own"), envScopes)
	SetGeoIPPath = config.NewString("geoip.database.path", "",
		config.Desc("GeoIP country database", "An MMDB file with countries (MaxMind GeoLite2 or GeoIP2 Country, DB-IP Country) on the routers' machine, for country conditions and the countries in analytics. Empty: the DB-IP Lite file from Settings › GeoIP when downloaded, else none."),
		config.In(config.ScopeInstance), config.GroupOf("GeoIP"))
	SetGeoIPASNPath = config.NewString("geoip.asn.path", "",
		config.Desc("GeoIP ASN database", "An optional MMDB file with networks (autonomous systems), for the network names in analytics. Empty: the DB-IP Lite ASN file when downloaded, else none."),
		config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("GeoIP"))
)

// GateBase is set by the core (core/api with core/challenge): the address of
// the core's reserved-path server, the token routers send it, and each
// project's clearance keys (created when missing), newest first. nil: gated
// routes run without the core (no challenge page; challenges never clear).
var GateBase func(ctx context.Context, projectIDs []string) (core, token string, keys map[string][]gate.Key)

// GeoIPDownloaded returns the downloaded DB-IP Lite file of an edition
// ("country", "asn") when it is installed, else "". Set by core/api.
var GeoIPDownloaded func(edition string) string

// GeoIPPath is the country database routers read: geoip.database.path,
// else the downloaded DB-IP Lite file, else "".
func GeoIPPath(cfg *config.Resolver) string {
	if p := SetGeoIPPath.Get(cfg, config.Instance); p != "" {
		return p
	}
	if GeoIPDownloaded != nil {
		return GeoIPDownloaded("country")
	}
	return ""
}

// GeoIPReady reports whether a country database is set and the file exists,
// and if not, what to do (for the stage check and the analytics panel).
func GeoIPReady(cfg *config.Resolver) (bool, string) {
	p := GeoIPPath(cfg)
	if p == "" {
		return false, "no GeoIP database is set up, so country conditions cannot run; download DB-IP Lite in Settings › GeoIP (or run `kild geoip download country`), or set geoip.database.path to an MMDB file"
	}
	if _, err := os.Stat(p); err != nil {
		return false, "the GeoIP database " + p + " cannot be read (" + err.Error() + "); fix geoip.database.path or download DB-IP Lite in Settings › GeoIP"
	}
	return true, ""
}

// GateCheck gives a later stage's config for one route (the access policy
// in wave 2, the WAF in wave 7), or nil to leave it out. A route with any
// check gets a gate config even without gate rules.
type GateCheck func(ctx context.Context, rt *ingressv1.HttpRoute, m deploy.RouteMeta, res *domain.Resource) json.RawMessage

var gateChecks = map[string]GateCheck{}

// RegisterGateCheck adds a stage by its name in gate.Config.Checks (from an
// init function; the router side registers with gate.RegisterCheck).
func RegisterGateCheck(name string, f GateCheck) { gateChecks[name] = f }

// gated is a route waiting for its gate config.
type gated struct {
	rt     *ingressv1.HttpRoute
	m      deploy.RouteMeta
	c      config.Chain
	checks map[string]json.RawMessage
}

// gateRoute sets a route's body limit and tells whether it needs a gate
// config (filled by fillGates once every route is known, so the keys of all
// projects are read at once).
func (s *Service) gateRoute(ctx context.Context, rt *ingressv1.HttpRoute, m deploy.RouteMeta, res *domain.Resource, sc ServiceConfig, c config.Chain) *gated {
	if sc.MaxBodyBytes != nil {
		rt.MaxBodyBytes = uint64(max(0, *sc.MaxBodyBytes))
	} else {
		rt.MaxBodyBytes = uint64(max(0, SetBodyMax.Get(s.cfg, c)))
	}
	if !FlagGate.On(s.cfg, c) {
		// Rules staged while it was on: the gate actions are left out, so no
		// router challenges with nothing to clear it.
		if rt.RulesJson != "" && router.UsesGate(sc.Rules) {
			kept := slices.DeleteFunc(slices.Clone(sc.Rules), func(r router.Rule) bool { return slices.Contains(router.GateActions, r.Then.Type) })
			raw, _ := json.Marshal(kept)
			rt.RulesJson = string(raw)
		}
		return nil
	}
	g := &gated{rt: rt, m: m, c: c}
	names := make([]string, 0, len(gateChecks))
	for n := range gateChecks {
		names = append(names, n)
	}
	sort.Strings(names)
	if rt.CoreStream { // TCP addresses: the core checks access itself, and there is no HTTP for the WAF to read
		names = nil
	}
	for _, n := range names {
		if raw := gateChecks[n](ctx, rt, m, res); raw != nil {
			if g.checks == nil {
				g.checks = map[string]json.RawMessage{}
			}
			g.checks[n] = raw
		}
	}
	if rt.RulesJson == "" && g.checks == nil {
		return nil
	}
	if g.checks == nil && !router.UsesGate(sc.Rules) {
		return nil
	}
	return g
}

// fillGates writes the gate config of every gated route.
func (s *Service) fillGates(ctx context.Context, gs []*gated) {
	if len(gs) == 0 {
		return
	}
	var core, token string
	var keys map[string][]gate.Key
	if GateBase != nil {
		seen := map[string]bool{}
		var pids []string
		for _, g := range gs {
			if !seen[g.m.ProjectID] {
				seen[g.m.ProjectID] = true
				pids = append(pids, g.m.ProjectID)
			}
		}
		core, token, keys = GateBase(ctx, pids)
	}
	geo := GeoIPPath(s.cfg)
	reserved := SetReservedPath.Get(s.cfg, config.Instance)
	maxKeys, maxDelayed := SetRateMaxKeys.Get(s.cfg, config.Instance), SetRateMaxDelayed.Get(s.cfg, config.Instance)
	for _, g := range gs {
		cfg := gate.Config{Version: 1, Resource: g.rt.ResourceId, Project: g.m.ProjectID, Keys: keys[g.m.ProjectID], Reserved: reserved,
			Core: core, Token: token, Clearance: int(SetClearance.Get(s.cfg, g.c) / time.Second), GeoIP: geo,
			Rate:   gate.Rate{MaxKeys: maxKeys, IPv6Prefix: SetRateIPv6Prefix.Get(s.cfg, g.c), MaxDelayMs: setZero(int(SetRateMaxDelay.Get(s.cfg, g.c) / time.Millisecond)), MaxDelayed: setZero(maxDelayed)},
			Checks: g.checks}
		raw, _ := json.Marshal(cfg)
		g.rt.GateJson = string(raw)
	}
}

// setZero sends a setting of 0 as -1: in gate_json 0 means the gate's default.
func setZero(v int) int {
	if v == 0 {
		return -1
	}
	return v
}
