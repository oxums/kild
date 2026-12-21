package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
	rwaf "github.com/lu2000luk/kild/core/router/waf"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/waf"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The web application firewall (D217, D295 to D298): a service's
// config.waf (staged like every setting, checked here), the bundled Core
// Rule Set's rules, and "add an exclusion for this rule on this path",
// which stages the change in the caller's draft. The router side is
// core/router/waf in n/caddy; matches reach the HTTP logs as gate=waf with
// the rule ids in rule_id ("waf:942100,…", "waf-detect:…", "waf-error").

var wafProp = x{"x-kild-impact": "none", "type": "object", "title": "Web application firewall",
	"description": "The OWASP Core Rule Set at the router (n/caddy, D217). Unset fields follow the waf.* settings.",
	"properties": x{
		"enabled":   x{"type": "boolean"},
		"mode":      x{"type": "string", "enum": []string{gate.WAFDetect, gate.WAFBlock}},
		"paranoia":  x{"type": "integer", "minimum": 1, "maximum": 4},
		"threshold": x{"type": "integer", "minimum": 1, "maximum": 10_000},
		"exclusions": x{"type": "array", "maxItems": 10_000, "items": x{"type": "object", "required": []string{"rules"}, "properties": x{
			"rules": x{"type": "array", "minItems": 1, "maxItems": 500, "items": x{"type": "integer"}},
			"path":  x{"type": "string", "maxLength": 512},
		}}},
	},
	"x-ui": x{"hidden": true, "docs": docs + "#web-application-firewall"}}

func init() { serviceSchema = withProps(serviceSchema, map[string]any{"waf": wafProp}) }

// checkWAFConfig refuses a config.waf with bad fields (checkConfig).
func (s *Server) checkWAFConfig(k domain.ResourceKind, cfg map[string]any) error {
	raw, ok := cfg["waf"]
	if !ok || raw == nil {
		return nil
	}
	if k != domain.KindService {
		return fmt.Errorf("%w: config.waf: only services take a web application firewall", store.ErrInvalid)
	}
	var p waf.WAFPolicy
	if err := remarshal(raw, &p); err != nil {
		return fmt.Errorf("%w: config.waf: %v. Write it as in the docs (Web application firewall)", store.ErrInvalid, err)
	}
	if errs := p.Validate(waf.SetMaxExclusions.Get(s.cfg, config.Instance)); len(errs) > 0 {
		return fmt.Errorf("%w: %s", store.ErrInvalid, strings.Join(errs, "; "))
	}
	return nil
}

// checkWAFStage refuses a config.waf this instance cannot run where it is
// staged: the flag off, a router without the firewall, one rule set over
// waf.engines.max.
func (s *Server) checkWAFStage(ctx context.Context, e *domain.Environment, rid string, cfg map[string]any) error {
	raw, ok := cfg["waf"]
	if !ok || raw == nil || s.waf == nil {
		return nil
	}
	var p waf.WAFPolicy
	if err := remarshal(raw, &p); err != nil {
		return nil // checkWAFConfig reported it
	}
	if errs := s.waf.CheckStage(ctx, rid, e.ProjectID, e.ID, p, s.routersWithoutWAF(ctx)); len(errs) > 0 {
		return fmt.Errorf("%w: %s. Fix them in the service's Router tab (Firewall) and stage again", store.ErrInvalid, strings.Join(errs, "; "))
	}
	return nil
}

// routersWithoutWAF names enabled routers that cannot run the firewall.
func (s *Server) routersWithoutWAF(ctx context.Context) []string {
	insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress)
	if err != nil {
		return nil
	}
	var out []string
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
		if !res.Msg.Capabilities.GetWaf() {
			out = append(out, in.ID)
		}
	}
	return out
}

// WAFView is a service's firewall.
type WAFView struct {
	Policy         waf.WAFPolicy  `json:"policy" doc:"The service's own config.waf, as in your draft when you have one."`
	Own            bool           `json:"own" doc:"The service sets config.waf itself."`
	Effective      gate.WAFConfig `json:"effective" doc:"What the router runs with the settings filled in."`
	On             bool           `json:"on" doc:"The firewall runs for this service."`
	Inherited      gate.WAFConfig `json:"inherited" doc:"What the settings give a service that sets nothing."`
	InheritedOn    bool           `json:"inheritedOn"`
	Flag           bool           `json:"flag" doc:"flags.waf is on."`
	RoutersWithout []string       `json:"routersWithout" doc:"Enabled routers that cannot run the firewall (only n/caddy can)."`
	Engines        int            `json:"engines" doc:"Distinct compiled rule sets the routes need now."`
	EnginesMax     int            `json:"enginesMax" doc:"waf.engines.max."`
	Version        string         `json:"version" doc:"The bundled OWASP Core Rule Set release."`
	CanEdit        bool           `json:"canEdit"`
}

// WAFRuleList is the bundled rule set.
type WAFRuleList struct {
	Version string            `json:"version"`
	Rules   []waf.WAFRuleView `json:"rules"`
}

// WAFExclusionInput adds an exclusion.
type WAFExclusionInput struct {
	Rules []int  `json:"rules" minItems:"1" maxItems:"500" doc:"Rule ids from the HTTP log line, such as 942100."`
	Path  string `json:"path,omitempty" maxLength:"512" doc:"/exact, /prefix/* or empty for every path."`
}

func (s *Server) registerWAF() {
	s.waf = waf.New(s.cfg, func(ctx context.Context, pid string) string {
		if p, err := s.st.GetProject(ctx, pid); err == nil {
			return p.WorkspaceID
		}
		return ""
	})
	edge.RegisterGateCheck(gate.WAFCheck, s.waf.RouteCheck)
	tags := []string{"Router"}

	huma.Register(s.api, huma.Operation{OperationID: "list-waf-rules", Method: http.MethodGet, Path: "/v1/waf/rules", Tags: tags,
		Summary:     "The firewall's rules",
		Description: "The detection rules of the bundled OWASP Core Rule Set: id, message, category, severity, the paranoia level it runs from, and a docs link (waf.rule_docs_url). An exclusion may name any of them."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body WAFRuleList }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body WAFRuleList }{WAFRuleList{Version: rwaf.Version, Rules: s.waf.Rules()}}, nil
		})

	type ruleIn struct {
		ID int `path:"rule" doc:"A Core Rule Set rule id, such as 942100."`
	}
	type docsOut struct {
		Status   int
		Location string `header:"Location"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "open-waf-rule-docs", Method: http.MethodGet, Path: "/v1/waf/rules/{rule}/docs", Tags: tags,
		Summary:     "Open a rule's docs",
		Description: "Redirects (302) to the rule's source and description in the Core Rule Set (waf.rule_docs_url), so a link can name the rule alone."},
		func(ctx context.Context, in *ruleIn) (*docsOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			r, ok := rwaf.Lookup(in.ID)
			if !ok {
				return nil, problem(http.StatusNotFound, "not_found", "Unknown rule",
					fmt.Sprintf("%d is not a detection rule of the bundled Core Rule Set %s. Check the id in the HTTP log line (waf:…), or list them with kild waf rules.", in.ID, rwaf.Version))
			}
			return &docsOut{Status: http.StatusFound, Location: waf.DocsURL(s.cfg, r)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-service-waf", Method: http.MethodGet, Path: "/v1/resources/{id}/waf", Tags: tags,
		Summary:     "A service's web application firewall",
		Description: "Its own config.waf (as in your draft), what the router runs with the settings filled in, and what stands in the way (the flag, routers that cannot run it, the rule set cap). Change it by staging config.waf."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body WAFView }, error) {
			v, err := s.wafView(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body WAFView }{*v}, nil
		})

	type exclIn struct {
		ID   string `path:"id"`
		Body WAFExclusionInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "add-service-waf-exclusion", Method: http.MethodPost, Path: "/v1/resources/{id}/waf/exclusions", Tags: tags,
		Summary: "Add a firewall exclusion",
		Description: "Stages config.waf with these rules skipped on the path (merged into an exclusion for the same path) in your draft; it applies with your other changes. " +
			"The usual fix for a false positive found in the HTTP logs. Needs edit rights; audited."},
		func(ctx context.Context, in *exclIn) (*struct{ Body WAFView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if r.Kind != domain.KindService {
				return nil, s.fail(fmt.Errorf("%w: only services have a firewall", store.ErrInvalid))
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			if d := doc.Resources[in.ID]; d != nil {
				r = d
			}
			before, _ := waf.Of(r)
			pol := waf.AddExclusion(before, in.Body.Path, in.Body.Rules...)
			cfg := map[string]any{"waf": pol}
			if err := s.checkWAFConfig(r.Kind, cfg); err != nil {
				return nil, s.fail(err)
			}
			if err := s.checkWAFStage(ctx, e, in.ID, cfg); err != nil {
				return nil, s.fail(err)
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := s.stagePatch(ctx, tx, e, domain.Patch{ResourceID: in.ID, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"spec": map[string]any{"config": cfg}})}); err != nil {
					return err
				}
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "waf.exclusion.add", TargetKind: "service", TargetID: in.ID, TargetName: r.Name,
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Before: before, After: pol, Meta: map[string]any{"rules": in.Body.Rules, "path": in.Body.Path}})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.wafView(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body WAFView }{*v}, nil
		})
}

func (s *Server) wafView(ctx context.Context, id string) (*WAFView, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	e, pr, _, r, err := s.resource(ctx, p, authz.Read, id)
	if err != nil {
		return nil, err
	}
	if doc, err := s.draftOrHead(ctx, p, e); err == nil && doc.Resources[id] != nil {
		r = doc.Resources[id]
	}
	can, _ := s.Authz.Can(ctx, p, authz.Edit, authz.Resource{Kind: authz.KindEnvironment, ID: e.ID, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Env: e})
	c := s.waf.Chain(ctx, pr.ID, e.ID)
	pol, own := waf.Of(r)
	v := &WAFView{Policy: pol, Own: own, Flag: waf.Flag.On(s.cfg, c), RoutersWithout: s.routersWithoutWAF(ctx), Engines: len(s.waf.Engines("")),
		EnginesMax: waf.SetMaxEngines.Get(s.cfg, config.Instance), Version: rwaf.Version, CanEdit: can}
	v.Effective, v.On = waf.Effective(s.cfg, c, pol)
	v.Inherited, v.InheritedOn = waf.Effective(s.cfg, c, waf.WAFPolicy{})
	v.On = v.On && v.Flag
	if v.RoutersWithout == nil {
		v.RoutersWithout = []string{}
	}
	return v, nil
}
