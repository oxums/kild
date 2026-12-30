package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Router rules, custom pages and maintenance (core/router, D62). Rules and a
// service's own pages are service config (routerRules, errorPages): staged
// and applied like every setting, validated here when staged
// (checkRouterConfig). Project default pages and maintenance are switched
// directly, audited, and pushed to the routers at once. Live updates:
// router.maintenance.updated on env.<id>, router.pages.updated and
// certificate.* on project.<id>.

// initRouter wires core/router/edge into the deploy engine. Called from registerRouter.
func (s *Server) initRouter() {
	s.edge = edge.New(s.st, s.cfg, s.p2.notify, s.log)
	deploy.DecorateRoutes = s.edge.Decorate
	deploy.WakePage, deploy.WakeLink = s.edge.WakePage, s.wakeLink
	checkRouterConfig = s.checkRouterConfig
}

func (s *Server) startRouter(ctx context.Context) {
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.edge.Run(ctx) }()
	s.startGate(ctx) // the challenge pages' listener, the GeoIP refresh (ops_gate.go)
}

// routerCaps is what every enabled router can run (the intersection), so a
// rule staged here works whichever router serves the service.
func (s *Server) routerCaps(ctx context.Context) router.Caps {
	caps := router.Caps{Fields: router.Fields, Actions: router.Actions}
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	if err != nil {
		return caps
	}
	for _, in := range insts {
		if !in.Enabled {
			continue
		}
		c, err := s.deploy.Components().Ingress(in.ID)
		if err != nil {
			continue
		}
		res, err := c.GetCapabilities(ctx, connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
		if err != nil || res.Msg.Capabilities.GetRole() != ingressv1.Role_ROLE_ROUTER {
			continue
		}
		keep := func(have, theirs []string) []string {
			return slices.DeleteFunc(slices.Clone(have), func(v string) bool { return !slices.Contains(theirs, v) })
		}
		caps.Fields = keep(caps.Fields, res.Msg.Capabilities.RuleFields)
		caps.Actions = keep(caps.Actions, res.Msg.Capabilities.RuleActions)
	}
	return caps
}

// checkRouterConfig validates the router keys of a staged service config.
func (s *Server) checkRouterConfig(k domain.ResourceKind, set map[string]any) error {
	if k != domain.KindService {
		return nil
	}
	raw, hasRules := set["routerRules"]
	pages, hasPages := set["errorPages"]
	building, hasBuilding := set["buildingPage"]
	tracing, hasTracing := set["tracing"]
	maxBody, hasMaxBody := set["maxBodyBytes"]
	if !hasRules && !hasPages && !hasBuilding && !hasTracing && !hasMaxBody {
		return nil
	}
	var errs []string
	if _, ok := building.(bool); hasBuilding && !ok {
		errs = append(errs, fmt.Sprintf("config.buildingPage: %v is not true or false; set true to show the building page, false to hide it, or null to follow router.pages.building", building))
	}
	if _, ok := tracing.(bool); hasTracing && !ok {
		errs = append(errs, fmt.Sprintf("config.tracing: %v is not true or false; set true to trace every request, false not to, or null to follow router.tracing.enabled", tracing))
	}
	if hasRules {
		var rs []router.Rule
		if err := remarshal(raw, &rs); err != nil {
			errs = append(errs, "config.routerRules: not a list of rules ("+err.Error()+")")
		} else if err := router.Validate(rs, s.edge.Limits(config.Instance), s.routerCaps(context.Background()), nil); err != nil {
			errs = append(errs, "config.routerRules: "+err.Error())
		} else {
			errs = append(errs, s.checkGateRules(rs)...)
		}
	}
	var n *int64
	if hasMaxBody && (remarshal(maxBody, &n) != nil || n != nil && *n < 0) {
		errs = append(errs, fmt.Sprintf("config.maxBodyBytes: %v is not a whole number of bytes of 0 or more; set e.g. 10485760 for 10 MB, 0 for no limit, or null to follow router.body.max_bytes", maxBody))
	}
	if hasPages {
		var p router.Pages
		if err := remarshal(pages, &p); err != nil {
			errs = append(errs, "config.errorPages: "+err.Error())
		} else if err := router.ValidatePages(p, edge.SetPagesMax.Get(s.cfg, config.Instance)); err != nil {
			errs = append(errs, "config.errorPages: "+err.Error())
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s. Fix them in the service's Router tab and stage again", store.ErrInvalid, strings.Join(errs, "; "))
}

func remarshal(v any, out any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// checkRouterConfig is set by initRouter; checkConfig (schemas.go) calls it.
var checkRouterConfig func(k domain.ResourceKind, set map[string]any) error

// RouterFormat describes the rule format for editors and API clients.
type RouterFormat struct {
	Fields           []string     `json:"fields"`
	Ops              []string     `json:"ops"`
	Actions          []string     `json:"actions"`
	Terminal         []string     `json:"terminal" doc:"Actions that end the request at the router."`
	Supported        router.Caps  `json:"supported" doc:"Fields and actions every enabled router can run; others are refused when staged."`
	Placeholders     []string     `json:"placeholders" doc:"For redirect locations and rewrite paths, plus $1–$9."`
	PagePlaceholders []string     `json:"pagePlaceholders"`
	Limits           RouterLimits `json:"limits"`
	BuiltinPages     router.Pages `json:"builtinPages" doc:"Kild's own pages, a starting point for custom ones."`
	Building         BuildingPage `json:"building" doc:"The building page's settings for the project."`
	Tracing          bool         `json:"tracing" doc:"router.tracing.enabled: whether a service without config.tracing has its requests traced."`
}

// BuildingPage is how the project's building page is set (router.pages.*).
type BuildingPage struct {
	Enabled     bool   `json:"enabled" doc:"router.pages.building: what a service without config.buildingPage does."`
	EnabledFrom string `json:"enabledFrom" doc:"Where enabled is set: default, file, env, instance, workspace or project."`
	RetryAfter  int    `json:"retryAfter" doc:"router.pages.deploying_retry: seconds between checks."`
	Accent      string `json:"accent" doc:"router.pages.accent: {{accent}} in pages."`
}

// RouterLimits are the limits that apply to a project.
type RouterLimits struct {
	MaxRules      int `json:"maxRules"`
	MaxConditions int `json:"maxConditions"`
	MaxValues     int `json:"maxValues"`
	MaxBodyBytes  int `json:"maxBodyBytes"`
	MaxPattern    int `json:"maxPattern"`
	MaxPageBytes  int `json:"maxPageBytes"`
	MaxBypass     int `json:"maxBypass"`
}

// TryResult is a "Try a request" answer.
type TryResult struct {
	Valid  bool           `json:"valid"`
	Errors []router.Error `json:"errors,omitempty" doc:"Problems with the rules (JSON pointers under the rules array); nothing ran."`
	Result *router.Result `json:"result,omitempty"`
}

// MaintenanceView is a service's maintenance mode.
type MaintenanceView struct {
	router.Maintenance
	Active          bool      `json:"active" doc:"On right now."`
	UpdatedAt       time.Time `json:"updatedAt,omitzero"`
	TeamBypass      bool      `json:"teamBypass" doc:"Team members get through: allowTeam, else teamDefault."`
	TeamDefault     bool      `json:"teamDefault" doc:"router.maintenance.allow_team for this service's environment: what an absent allowTeam means."`
	TeamDefaultFrom string    `json:"teamDefaultFrom" doc:"Where teamDefault is set: default, file, env, instance, workspace, project or environment."`
}

// BypassLink is a team member's way past a service's maintenance page (D66).
type BypassLink struct {
	URL       string    `json:"url" doc:"Open it in a browser: the router sets a cookie and redirects to the same address without the secret. Anyone holding it gets through, so share it only with your team."`
	ExpiresAt time.Time `json:"expiresAt" doc:"When the cookie it sets runs out (router.maintenance.bypass_ttl), or when maintenance is scheduled to end if sooner. Switching maintenance off ends every link at once."`
}

// serviceURL is where a service is served: its URL, else its first custom
// then generated domain ("" when it has none).
func serviceURL(r *domain.Resource) string {
	sp := specOf(r)
	if sp.URL != "" {
		return sp.URL
	}
	var doms []struct {
		Kind string `json:"kind"`
		Host string `json:"host"`
	}
	_ = remarshal(sp.Config["domains"], &doms)
	for _, kind := range []string{"custom", "generated"} {
		for _, d := range doms {
			if d.Kind == kind && d.Host != "" {
				return "https://" + d.Host
			}
		}
	}
	return ""
}

// bypassURL puts the secret on base (scheme and host) at path ("/x?y=1#z").
func bypassURL(base, path, secret string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("the service's address %q is not a URL", base)
	}
	ref, err := url.Parse(path)
	if err != nil || ref.Scheme != "" || ref.Host != "" || !strings.HasPrefix(ref.Path, "/") {
		return "", fmt.Errorf("%w: path %q is not a path on the service; write it like /admin?tab=users", store.ErrInvalid, path)
	}
	q := ref.Query()
	q.Set(router.BypassQuery, secret)
	out := url.URL{Scheme: u.Scheme, Host: u.Host, Path: ref.Path, RawQuery: q.Encode(), Fragment: ref.Fragment}
	return out.String(), nil
}

// RuleHits counts how often each rule decided a request.
type RuleHits struct {
	Since time.Time         `json:"since"`
	Hits  map[string]uint64 `json:"hits" doc:"By rule id; maintenance under \"maintenance\"."`
	Note  string            `json:"note,omitempty"`
}

func (s *Server) registerRouter() {
	s.initRouter()
	s.registerGate() // rate limits, challenges, firewall presets, GeoIP (ops_gate.go)
	s.registerWAF()  // the managed rule set (ops_waf.go, D217)
	tags := []string{"Router"}

	huma.Register(s.api, huma.Operation{OperationID: "get-router-format", Method: http.MethodGet, Path: "/v1/router/format", Tags: tags,
		Summary: "Router rule format",
		Description: "Fields, operators, actions and placeholders of router rules (core/router), what the enabled routers support, and the limits " +
			"for a project (project query). Rules are set as a service's config.routerRules, pages as config.errorPages."},
		func(ctx context.Context, in *struct {
			Project string `query:"project" doc:"Project id, for its limits."`
		}) (*struct{ Body RouterFormat }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			c := s.edge.Chain(ctx, in.Project, "")
			l := s.edge.Limits(c)
			on := s.cfg.Resolve(edge.SetBuildingPage.Key, c)
			from := string(on.Source)
			if on.Ref != nil {
				from = string(on.Ref.Scope)
			}
			enabled, _ := on.Value.(bool)
			return &struct{ Body RouterFormat }{RouterFormat{
				Building: BuildingPage{Enabled: enabled, EnabledFrom: from, RetryAfter: max(1, edge.SetDeployingRetry.Get(s.cfg, c)), Accent: edge.SetPagesAccent.Get(s.cfg, c)},
				Fields:   router.Fields, Ops: router.Ops, Actions: router.Actions, Terminal: []string{"block", "redirect", "respond"},
				Supported: s.routerCaps(ctx), Placeholders: router.Placeholders, PagePlaceholders: router.PagePlaceholders, BuiltinPages: router.BuiltinPages(edge.SetAutoRetry.Get(s.cfg, c)),
				Tracing: edge.SetTracing.Get(s.cfg, c),
				Limits: RouterLimits{MaxRules: l.MaxRules, MaxConditions: l.MaxConditions, MaxValues: l.MaxValues, MaxBodyBytes: l.MaxBodyBytes, MaxPattern: l.MaxPattern,
					MaxPageBytes: edge.SetPagesMax.Get(s.cfg, c), MaxBypass: edge.SetMaxBypass.Get(s.cfg, c)}}}, nil
		})

	type tryIn struct {
		ID   string `path:"id" doc:"Service id."`
		Body struct {
			Rules   *[]router.Rule `json:"rules,omitempty" doc:"Rules to try (the editor's draft). Absent: the applied ones."`
			Request router.Request `json:"request"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "try-router-rules", Method: http.MethodPost, Path: "/v1/resources/{id}/router/try", Tags: tags,
		Summary: "Try a request against router rules",
		Description: "Validates the rules (as staging would, route targets included) and runs Kild's own evaluator on the request: which rule " +
			"matched and why, and what the service or the client gets. Needs no running router."},
		func(ctx context.Context, in *tryIn) (*struct{ Body TryResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, pr, head, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			rules := edge.ConfigOf(r).Rules
			if in.Body.Rules != nil {
				rules = *in.Body.Rules
			}
			services := map[string]bool{}
			for id, o := range head.Document.Resources {
				if id != in.ID && o.Kind == domain.KindService {
					services[id] = true
				}
			}
			out := TryResult{Valid: true}
			if err := router.Validate(rules, s.edge.Limits(edge.ChainEnv(pr.WorkspaceID, pr.ID, "")), s.routerCaps(ctx), services); err != nil {
				var es router.Errors
				if errors.As(err, &es) {
					out.Errors = es
				}
				out.Valid = false
				return &struct{ Body TryResult }{out}, nil
			}
			if out.Result, err = router.Evaluate(rules, in.Body.Request); err != nil {
				return nil, s.fail(fmt.Errorf("%w: %v", store.ErrInvalid, err))
			}
			return &struct{ Body TryResult }{out}, nil
		})

	type hitsIn struct {
		ID    string `path:"id"`
		Hours int    `query:"hours" minimum:"1" maximum:"720" default:"24" doc:"Look back this many hours."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "router-rule-hits", Method: http.MethodGet, Path: "/v1/resources/{id}/router/hits", Tags: tags,
		Summary:     "How often each rule decided",
		Description: "Counts HTTP log lines by rule_id (the router logs the terminal rule that answered). Open the HTTP logs filtered by @rule_id=<id> to see the requests."},
		func(ctx context.Context, in *hitsIn) (*struct{ Body RuleHits }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			end := time.Now()
			start := end.Add(-time.Duration(in.Hours) * time.Hour)
			out := RuleHits{Since: start, Hits: map[string]uint64{}}
			ids := []string{"maintenance"}
			for _, rule := range edge.ConfigOf(r).Rules {
				if router.Terminal(rule.Then.Type) {
					ids = append(ids, rule.ID)
				}
			}
			// shortcut: one CountLogs per rule (at most router.rules.max_per_service + 1); add a group-by to the telemetry contract when rule lists grow.
			for _, id := range ids {
				_, n, err := s.countLogs(ctx, fmt.Sprintf("@rule_id=%s project=%s environment=%s service=%s", id, pr.ID, e.ID, in.ID), start.UnixMilli(), end.UnixMilli(), 0)
				if err != nil {
					out.Note = "Hit counts need the telemetry store: " + err.Error()
					break
				}
				out.Hits[id] = n
			}
			return &struct{ Body RuleHits }{out}, nil
		})

	maintView := func(m router.Maintenance, at time.Time, c config.Chain) MaintenanceView {
		def := s.cfg.Resolve(edge.SetAllowTeam.Key, c)
		from := string(def.Source)
		if def.Ref != nil {
			from = string(def.Ref.Scope)
		}
		on, _ := def.Value.(bool)
		team := on
		if m.AllowTeam != nil {
			team = *m.AllowTeam
		}
		return MaintenanceView{Maintenance: m, Active: m.Active(time.Now()), UpdatedAt: at, TeamBypass: team, TeamDefault: on, TeamDefaultFrom: from}
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-maintenance", Method: http.MethodGet, Path: "/v1/resources/{id}/maintenance", Tags: tags,
		Summary: "A service's maintenance mode"},
		func(ctx context.Context, in *resourceIn) (*struct{ Body MaintenanceView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			m, at, err := s.edge.MaintenanceOf(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body MaintenanceView }{maintView(m, at, edge.ChainEnv(pr.WorkspaceID, pr.ID, e.ID))}, nil
		})

	type maintIn struct {
		ID   string `path:"id"`
		Body struct {
			router.Maintenance
			Confirm bool `json:"confirm,omitempty" doc:"Required to switch maintenance on or schedule it: visitors get the maintenance page instead of the app."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-maintenance", Method: http.MethodPut, Path: "/v1/resources/{id}/maintenance", Tags: tags,
		Summary: "Switch maintenance mode",
		Description: "On, scheduled (startsAt/endsAt) or off. Takes effect within a moment on every router, without a deploy; the router serves the " +
			"maintenance page with 503 and Retry-After to everyone outside bypass, and to team members only when allowTeam is off. Switching it on needs confirm " +
			"and makes a new team-bypass secret, so earlier team links stop working. Audited."},
		func(ctx context.Context, in *maintIn) (*struct{ Body MaintenanceView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			m := in.Body.Maintenance
			chain := edge.ChainEnv(pr.WorkspaceID, pr.ID, e.ID)
			if m.Enabled && !in.Body.Confirm {
				return nil, s.fail(problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Maintenance mode takes "+r.Name+" offline for visitors outside the bypass list. Repeat the request with \"confirm\": true."))
			}
			var at time.Time
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				before, _, err := s.edge.MaintenanceOf(ctx, tx, in.ID)
				if err != nil {
					return err
				}
				if err := s.edge.SetMaintenance(ctx, tx, pr.ID, in.ID, m); err != nil {
					return err
				}
				action := "router.maintenance.off"
				if m.Enabled {
					action = "router.maintenance.on"
				}
				if err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "resource", TargetID: in.ID, TargetName: r.Name,
					ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID, Before: before, After: m}); err != nil {
					return err
				}
				at = time.Now()
				return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), "router.maintenance.updated", in.ID, maintView(m, at, chain)))
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.deploy.ResyncRoutes()
			if s.p2.notify != nil {
				state := "off"
				switch {
				case m.Active(time.Now()):
					state = "on"
				case m.Enabled:
					state = "scheduled"
				}
				n := notify.Notification{Event: "maintenance.changed", Severity: notify.Info, ProjectID: pr.ID, EnvironmentID: e.ID, ResourceID: in.ID,
					Title: fmt.Sprintf("Maintenance mode %s for %s", state, r.Name), Body: m.Message, Link: "/p/" + pr.ID}
				if err := s.p2.notify.Send(ctx, n); err != nil {
					s.log.Warn("maintenance notification not sent", "resource", in.ID, "err", err)
				}
			}
			m, at, err = s.edge.MaintenanceOf(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body MaintenanceView }{maintView(m, at, chain)}, nil
		})

	type linkIn struct {
		ID   string `path:"id"`
		Path string `query:"path" maxLength:"2048" default:"/" doc:"Where to land on the service, e.g. /admin?tab=users."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-maintenance-bypass-link", Method: http.MethodPost, Path: "/v1/resources/{id}/maintenance/bypass-link", Tags: tags,
		Summary: "Get past maintenance as a team member",
		Description: "A link to the service that lets the browser opening it through the maintenance page (D66), for anyone who can read the service, while " +
			"team bypass is on (allowTeam, else router.maintenance.allow_team). The router answers the link with a 302 to the same address without the secret " +
			"and a cookie (HttpOnly, SameSite=Lax, Max-Age router.maintenance.bypass_ttl). The link works until maintenance is switched off. Audited."},
		func(ctx context.Context, in *linkIn) (*struct{ Body BypassLink }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := edge.ChainEnv(pr.WorkspaceID, pr.ID, e.ID)
			m, _, err := s.edge.MaintenanceOf(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			now := time.Now()
			switch {
			case !m.Enabled || m.EndsAt != nil && !now.Before(*m.EndsAt):
				return nil, s.fail(problem(http.StatusConflict, "maintenance_off", "Maintenance is off",
					r.Name+" is not in maintenance, so its address already reaches the app. Open it directly."))
			case !s.edge.TeamBypass(m, chain):
				return nil, s.fail(problem(http.StatusConflict, "team_bypass_off", "Team members don't get through",
					"Team bypass is off for "+r.Name+", so the router shows everyone the maintenance page. Turn on \"Team members get through\" in the service's Router tab, "+
						"or run: kild maintenance "+r.Name+" --allow-team"))
			}
			base := serviceURL(r)
			if base == "" {
				return nil, s.fail(problem(http.StatusConflict, "no_public_url", "No public address",
					r.Name+" has no public domain, so there is nothing to open. Add one in the service's Settings → Networking."))
			}
			secret, err := s.edge.BypassSecret(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if secret == "" {
				return nil, s.fail(problem(http.StatusConflict, "no_bypass_secret", "Maintenance predates team links",
					"Maintenance on "+r.Name+" was switched on before team links existed. Switch it off and on again to make one."))
			}
			link, err := bypassURL(base, in.Path, secret)
			if err != nil {
				return nil, s.fail(err)
			}
			exp := now.Add(edge.SetBypassTTL.Get(s.cfg, chain))
			if m.EndsAt != nil && m.EndsAt.Before(exp) {
				exp = *m.EndsAt
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "router.maintenance.bypass_link", TargetKind: "resource", TargetID: in.ID, TargetName: r.Name,
					ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body BypassLink }{BypassLink{URL: link, ExpiresAt: exp}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-project-error-pages", Method: http.MethodGet, Path: "/v1/projects/{id}/error-pages", Tags: tags,
		Summary: "A project's default error and maintenance pages", Description: "Services without their own page (config.errorPages) use these; empty ones fall back to Kild's built-in pages."},
		func(ctx context.Context, in *idPath) (*struct{ Body router.Pages }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			pg, err := s.edge.ProjectPages(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body router.Pages }{pg}, nil
		})

	type pagesIn struct {
		ID   string `path:"id"`
		Body router.Pages
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-project-error-pages", Method: http.MethodPut, Path: "/v1/projects/{id}/error-pages", Tags: tags,
		Summary: "Set a project's default pages", Description: "HTML with {{service}}, {{retry_after}}, {{request_id}} and {{status}}. Empty: Kild's page. Audited."},
		func(ctx context.Context, in *pagesIn) (*struct{ Body router.Pages }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := s.edge.SetProjectPages(ctx, tx, in.ID, in.Body); err != nil {
					return err
				}
				if err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "router.pages.updated", TargetKind: "project", TargetID: in.ID, TargetName: pr.Name,
					ProjectID: in.ID, WorkspaceID: pr.WorkspaceID}); err != nil {
					return err
				}
				return tx.Emit(store.NewEvent(ctx, domain.TopicProject(in.ID), "router.pages.updated", in.ID, in.Body))
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.deploy.ResyncRoutes()
			return &struct{ Body router.Pages }{in.Body}, nil
		})

	s.registerCerts()
}
