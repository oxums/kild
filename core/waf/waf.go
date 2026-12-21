// Package waf is the core side of the managed rule set (D217, D295 to
// D298): the settings, a service's config.waf (on or off, detect or block,
// paranoia level, threshold, exclusions), validation when it is staged and
// the route check that writes gate_json's checks.waf (edge.RegisterGateCheck).
// The engine itself runs in the router (core/router/waf, n/caddy only).
package waf

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
	rwaf "github.com/lu2000luk/kild/core/router/waf"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

var (
	envScopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)
	instance  = config.In(config.ScopeInstance)
	group     = config.GroupOf("Firewall")

	Flag = flags.Define("waf", true, flags.Beta, "Web application firewall",
		"The managed rule set (Coraza with the OWASP Core Rule Set) on services' Router tab. Off: config.waf is refused when staged and left out of route tables.")

	SetEnabled = config.NewBool("waf.enabled", false,
		config.Desc("Web application firewall", "Inspect requests with the OWASP Core Rule Set at the router (n/caddy) for services that do not choose for themselves. Detect only logs what would be blocked."),
		envScopes, group)
	SetMode = config.NewEnum("waf.mode", gate.WAFDetect, []string{gate.WAFDetect, gate.WAFBlock},
		config.Desc("Firewall mode", "detect logs what the rule set would block (start here and look for false positives in the HTTP logs); block answers 403."),
		envScopes, group)
	SetParanoia = config.NewInt("waf.paranoia", 1,
		config.Desc("Paranoia level", "1 catches common attacks with few false positives; 2 and 3 catch more and need exclusions for most apps; 4 is for high-security sites willing to tune many rules."),
		config.Range(1, 4), envScopes, group)
	SetThreshold = config.NewInt("waf.threshold", 5,
		config.Desc("Anomaly threshold", "The inbound anomaly score that blocks a request. Each matching rule adds to it (critical 5, error 4, warning 3, notice 2), so 5 blocks on one critical match; raise it to block only on several."),
		config.Range(1, 10_000), envScopes, group, config.IsAdvanced())
	SetMethods = config.NewString("waf.allowed_methods", "GET HEAD POST OPTIONS PUT PATCH DELETE",
		config.Desc("Allowed methods", "Request methods the rule set lets through (rule 911100 flags any other). The Core Rule Set's own default leaves out PUT, PATCH and DELETE, which most APIs use."),
		envScopes, group, config.IsAdvanced(), config.CheckedBy(checkMethods))
	SetContentTypes = config.NewString("waf.allowed_content_types", "",
		config.Desc("Allowed body types", "Request body media types the rule set lets through, space separated (rule 920420 flags any other). Empty is the Core Rule Set's list: form, multipart, JSON and XML. Add application/octet-stream or text/plain when the service takes raw uploads; binary bodies then also need rule 920250 (UTF-8 encoding) excluded on the upload path."),
		envScopes, group, config.IsAdvanced(), config.CheckedBy(checkContentTypes))
	SetInspect = config.NewInt("waf.body.inspect_bytes", 128<<10,
		config.Desc("Body inspection limit", "How much of a request body the firewall reads and inspects; the rest streams to the service unread. Each request in flight holds up to this much memory at the router."),
		config.UnitOf("B"), config.Range(1024, 64<<20), envScopes, group, config.IsAdvanced())
	SetOversize = config.NewEnum("waf.body.on_oversize", gate.WAFPass, []string{gate.WAFPass, gate.WAFBlock},
		config.Desc("Bodies over the limit", "pass inspects the start of a larger body and lets it through; block answers 413 to any body over waf.body.inspect_bytes (safer, but breaks uploads)."),
		envScopes, group, config.IsAdvanced())
	SetOnError = config.NewEnum("waf.on_error", gate.WAFPass, []string{gate.WAFPass, gate.WAFBlock},
		config.Desc("When the firewall fails", "pass lets a request through when the engine errors or panics (it is logged as waf-error), so a firewall bug never takes a site down; block answers 503 instead."),
		envScopes, group, config.IsAdvanced())
	SetMaxEngines = config.NewInt("waf.engines.max", 16,
		config.Desc("Compiled rule sets per router", "Each distinct paranoia level, threshold, body limit, method list and body type list needs its own compiled rule set (tens of MB of memory at the router). Staging one more than this is refused."),
		config.Range(1, 256), instance, group, config.IsAdvanced())
	SetMaxLogRules = config.NewInt("waf.log.max_rules", 8,
		config.Desc("Rule ids per log line", "How many matched rule ids an HTTP log line names."),
		config.Range(1, 64), instance, group, config.IsAdvanced())
	SetMaxExclusions = config.NewInt("waf.exclusions.max", 100,
		config.Desc("Exclusions per service", "How many exclusions one service's firewall may have."),
		config.Range(1, 10_000), instance, group, config.IsAdvanced())
	SetDocsURL = config.NewString("waf.rule_docs_url", "https://github.com/coreruleset/coreruleset/blob/{version}/rules/{file}#L{line}",
		config.Desc("Rule docs link", "Where \"Open rule docs\" goes; {version}, {file}, {line} and {id} are filled in."),
		instance, group, config.IsAdvanced())
)

func checkContentTypes(v string) error {
	if !rwaf.ContentTypes(v) {
		return fmt.Errorf("list lower-case media types separated by spaces, like application/json application/octet-stream; leave it empty for the Core Rule Set's list")
	}
	return nil
}

func checkMethods(v string) error {
	if strings.Trim(v, "ABCDEFGHIJKLMNOPQRSTUVWXYZ ") != "" || strings.TrimSpace(v) == "" {
		return fmt.Errorf("list upper-case method names separated by spaces, like GET HEAD POST")
	}
	return nil
}

// WAFPolicy is a service's config.waf; unset fields follow the settings.
type WAFPolicy struct {
	Enabled    *bool               `json:"enabled,omitempty" doc:"On or off; unset: waf.enabled."`
	Mode       string              `json:"mode,omitempty" enum:"detect,block," doc:"detect or block; unset: waf.mode."`
	Paranoia   int                 `json:"paranoia,omitempty" minimum:"0" maximum:"4" doc:"1 to 4; unset: waf.paranoia."`
	Threshold  int                 `json:"threshold,omitempty" minimum:"0" maximum:"10000" doc:"Unset: waf.threshold."`
	Exclusions []gate.WAFExclusion `json:"exclusions,omitempty" doc:"Rules skipped everywhere or on a path."`
}

// Of reads a resource's config.waf: the policy and whether the key is set.
func Of(r *domain.Resource) (WAFPolicy, bool) {
	var s struct {
		Config struct {
			WAF *WAFPolicy `json:"waf"`
		} `json:"config"`
	}
	if r == nil || len(r.Spec) == 0 || json.Unmarshal(r.Spec, &s) != nil || s.Config.WAF == nil {
		return WAFPolicy{}, false
	}
	return *s.Config.WAF, true
}

// Validate lists what is wrong with a policy, each with what, why and fix.
// An exclusion naming a rule the bundled Core Rule Set does not have is
// refused (D296): it would silently skip nothing.
func (p WAFPolicy) Validate(maxExclusions int) []string {
	var errs []string
	if p.Mode != "" && p.Mode != gate.WAFDetect && p.Mode != gate.WAFBlock {
		errs = append(errs, fmt.Sprintf("config.waf.mode: %q is not a mode; use detect or block", p.Mode))
	}
	if p.Paranoia < 0 || p.Paranoia > 4 {
		errs = append(errs, fmt.Sprintf("config.waf.paranoia: %d is out of range; use 1 to 4 (1 has the fewest false positives)", p.Paranoia))
	}
	if p.Threshold < 0 || p.Threshold > 10_000 {
		errs = append(errs, fmt.Sprintf("config.waf.threshold: %d is out of range; use 1 to 10000 (5 blocks on one critical match)", p.Threshold))
	}
	if len(p.Exclusions) > maxExclusions {
		errs = append(errs, fmt.Sprintf("config.waf.exclusions: %d exclusions, over the limit of %d (waf.exclusions.max); merge exclusions for the same path, or raise the setting", len(p.Exclusions), maxExclusions))
	}
	for i, e := range p.Exclusions {
		at := "config.waf.exclusions." + strconv.Itoa(i)
		if pt := strings.TrimSpace(e.Path); pt != "" && pt != "*" && (!strings.HasPrefix(pt, "/") || strings.ContainsAny(pt, "?# \t") || len(pt) > 512) {
			errs = append(errs, at+".path: "+strconv.Quote(e.Path)+" is not a path; write /exact, /prefix/* or leave it empty for every path (no query string)")
		}
		if len(e.Rules) == 0 {
			errs = append(errs, at+".rules: an exclusion names at least one rule id, such as 942100; copy it from the HTTP log line (waf:…)")
		}
		for _, id := range e.Rules {
			if _, ok := rwaf.Lookup(id); ok {
				continue
			}
			switch {
			case id >= 949000 && id <= 949999:
				errs = append(errs, fmt.Sprintf("%s.rules: %d is the blocking evaluation, not a detection, so it cannot be excluded; to stop blocking, set mode to detect", at, id))
			default:
				errs = append(errs, fmt.Sprintf("%s.rules: %d is not a detection rule of the bundled Core Rule Set %s, so excluding it would skip nothing; copy the id from the HTTP log line (waf:…) or look it up with kild waf rules", at, id, rwaf.Version))
			}
		}
	}
	return errs
}

// Effective is the WAF a service runs along its settings chain, and whether it is on.
func Effective(cfg *config.Resolver, c config.Chain, p WAFPolicy) (gate.WAFConfig, bool) {
	on := SetEnabled.Get(cfg, c)
	if p.Enabled != nil {
		on = *p.Enabled
	}
	w := gate.WAFConfig{Mode: p.Mode, Paranoia: p.Paranoia, Threshold: p.Threshold, Exclusions: p.Exclusions,
		Methods: SetMethods.Get(cfg, c), ContentTypes: SetContentTypes.Get(cfg, c), InspectBytes: SetInspect.Get(cfg, c), OnOversize: SetOversize.Get(cfg, c), OnError: SetOnError.Get(cfg, c),
		MaxLogRules: SetMaxLogRules.Get(cfg, config.Instance), MaxEngines: SetMaxEngines.Get(cfg, config.Instance)}
	if w.Mode == "" {
		w.Mode = SetMode.Get(cfg, c)
	}
	if w.Paranoia == 0 {
		w.Paranoia = SetParanoia.Get(cfg, c)
	}
	if w.Threshold == 0 {
		w.Threshold = SetThreshold.Get(cfg, c)
	}
	return w, on
}

// DocsURL is a rule's docs link (waf.rule_docs_url).
func DocsURL(cfg *config.Resolver, r rwaf.WAFRule) string {
	return strings.NewReplacer("{version}", rwaf.Version, "{file}", r.File, "{line}", strconv.Itoa(r.Line), "{id}", strconv.Itoa(r.ID)).Replace(SetDocsURL.Get(cfg, config.Instance))
}

// Service writes routes' WAF configs and keeps which engines they need.
type Service struct {
	cfg *config.Resolver
	// Workspace returns a project's workspace (for the settings chain).
	Workspace func(ctx context.Context, projectID string) string
	now       func() time.Time

	mu   sync.Mutex
	ws   map[string]wsEntry
	used map[string]use // by route id
}

type wsEntry struct {
	id string
	at time.Time
}

// use is the engine a route needs.
type use struct {
	resource, key string
	at            time.Time
}

// memoTTL is how long a project's workspace is remembered (as access's memo, D238).
const memoTTL = time.Second

// stale drops a route nobody compiled for this long: route tables are sent
// again every deploy.routes.resync_interval (30 s), so it is gone.
const stale = time.Hour

// New makes the service.
func New(cfg *config.Resolver, workspace func(ctx context.Context, projectID string) string) *Service {
	return &Service{cfg: cfg, Workspace: workspace, now: time.Now, ws: map[string]wsEntry{}, used: map[string]use{}}
}

// Chain is a route's settings chain.
func (s *Service) Chain(ctx context.Context, projectID, envID string) config.Chain {
	s.mu.Lock()
	e, ok := s.ws[projectID]
	s.mu.Unlock()
	if !ok || s.now().Sub(e.at) > memoTTL {
		e = wsEntry{at: s.now()}
		if s.Workspace != nil {
			e.id = s.Workspace(ctx, projectID)
		}
		s.mu.Lock()
		s.ws[projectID] = e
		s.mu.Unlock()
	}
	return edge.ChainEnv(e.id, projectID, envID)
}

// RouteCheck is the WAF's gate config for one route (edge.RegisterGateCheck);
// nil when the service runs none.
func (s *Service) RouteCheck(ctx context.Context, rt *ingressv1.HttpRoute, m deploy.RouteMeta, res *domain.Resource) json.RawMessage {
	c := s.Chain(ctx, m.ProjectID, m.EnvironmentID)
	p, _ := Of(res)
	w, on := Effective(s.cfg, c, p)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !on || !Flag.On(s.cfg, c) || res == nil || res.Kind != domain.KindService {
		delete(s.used, rt.Id)
		return nil
	}
	s.used[rt.Id] = use{resource: rt.ResourceId, key: w.EngineKey(), at: s.now()}
	raw, _ := json.Marshal(w)
	return raw
}

// Engines counts the distinct engines routes need now, leaving out one
// resource's routes (the one being staged).
func (s *Service) Engines(except string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := map[string]bool{}
	for id, u := range s.used {
		if s.now().Sub(u.at) > stale {
			delete(s.used, id)
			continue
		}
		if u.resource != except {
			keys[u.key] = true
		}
	}
	return keys
}

// CheckStage refuses a staged config.waf the instance cannot run: invalid
// fields, a firewall while the flag is off, one engine too many, or a
// router that cannot run it. routersWithout names enabled routers lacking
// Capabilities.waf.
func (s *Service) CheckStage(ctx context.Context, rid, projectID, envID string, p WAFPolicy, routersWithout []string) []string {
	errs := p.Validate(SetMaxExclusions.Get(s.cfg, config.Instance))
	if len(errs) > 0 {
		return errs
	}
	c := s.Chain(ctx, projectID, envID)
	w, on := Effective(s.cfg, c, p)
	if !on {
		return nil
	}
	if !Flag.On(s.cfg, c) {
		return []string{"config.waf: the web application firewall is switched off (flags.waf); turn it on in Settings › Flags, or set enabled to false"}
	}
	if len(routersWithout) > 0 {
		errs = append(errs, "config.waf: the router "+strings.Join(routersWithout, ", ")+" cannot run the firewall, which reads request bodies; serve this service through n/caddy (Settings › Components), or set enabled to false")
	}
	keys := s.Engines(rid)
	if limit := SetMaxEngines.Get(s.cfg, config.Instance); !keys[w.EngineKey()] && len(keys) >= limit {
		errs = append(errs, fmt.Sprintf("config.waf: the routers already run %d distinct rule sets, the limit (waf.engines.max = %d); use the same paranoia level, threshold and body limit as another service, or raise waf.engines.max (each costs router memory)", len(keys), limit))
	}
	return errs
}

// WAFRuleView is a rule with its docs link.
type WAFRuleView struct {
	rwaf.WAFRule
	Docs string `json:"docs"`
}

// Rules lists the bundled detection rules with their docs links.
func (s *Service) Rules() []WAFRuleView {
	rs := rwaf.Rules()
	out := make([]WAFRuleView, len(rs))
	for i, r := range rs {
		out[i] = WAFRuleView{WAFRule: r, Docs: DocsURL(s.cfg, r)}
	}
	return out
}

// AddExclusion returns p with rule ids excluded on path, merged into an
// exclusion for the same path when there is one (no duplicates).
func AddExclusion(p WAFPolicy, path string, ids ...int) WAFPolicy {
	path = strings.TrimSpace(path)
	ex := slices.Clone(p.Exclusions)
	for i, e := range ex {
		if strings.TrimSpace(e.Path) == path {
			rules := slices.Clone(e.Rules)
			for _, id := range ids {
				if !slices.Contains(rules, id) {
					rules = append(rules, id)
				}
			}
			ex[i].Rules = rules
			p.Exclusions = ex
			return p
		}
	}
	p.Exclusions = append(ex, gate.WAFExclusion{Rules: slices.Compact(slices.Sorted(slices.Values(ids))), Path: path})
	return p
}
