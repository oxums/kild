package api

// The types of a TypeScript project file (D352, core/iac/ts). The server only
// describes itself; it never runs a project file.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/iac/ts"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/teams"
	"github.com/lu2000luk/kild/core/templates"
	"github.com/lu2000luk/kild/core/vars"
)

func (s *Server) registerIaCTypes() {
	type in struct {
		Project string `query:"project" doc:"A project id: also list the component instances it may use, and its database template defaults."`
		Format  string `query:"format" enum:"ts,json" default:"ts" doc:"ts: the file itself. json: the settings schemas, components and templates it is made from; the CLI writes the file from these, so it never runs code a server wrote."`
	}
	type out struct {
		ContentType  string `header:"Content-Type"`
		CacheControl string `header:"Cache-Control"`
		Body         []byte
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-project-file-types", Method: http.MethodGet, Path: ts.TypesPath, Tags: []string{"Infrastructure as code"},
		Summary: "Types for a TypeScript project file", Description: "`" + ts.GenFile + "`, which a `.kild/project.ts` imports: every setting of every resource kind on this server with its description and default, " +
			"component instance ids and database templates as completions, and the helpers. `kild types` writes it. The server never runs a project file."},
		func(ctx context.Context, in *in) (*out, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			types, err := s.iacTypes(ctx, p, in.Project)
			if err != nil {
				return nil, s.fail(err)
			}
			o := &out{ContentType: "text/plain; charset=utf-8", CacheControl: "private, no-cache"}
			if in.Format == "json" {
				o.ContentType = "application/json"
				o.Body, err = json.Marshal(types)
				if err != nil {
					return nil, s.fail(err)
				}
				return o, nil
			}
			o.Body, _ = ts.Generate(*types)
			return o, nil
		})
}

// iacKinds is the settings schema of every kind without the form's own hints; a kind equal to an earlier one names it.
var iacKinds = sync.OnceValue(func() map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for i, k := range domain.ResourceKinds {
		var v any
		_ = json.Unmarshal(configSchemaFor(k), &v)
		raw := mustJSON(withoutHints(v))
		for _, earlier := range domain.ResourceKinds[:i] {
			if bytes.Equal(out[string(earlier)], raw) {
				raw = mustJSON(earlier)
				break
			}
		}
		out[string(k)] = raw
	}
	return out
})

func withoutHints(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, x := range t {
			if !strings.HasPrefix(k, "x-") {
				out[k] = withoutHints(x)
			}
		}
		return out
	case []any:
		for i := range t {
			t[i] = withoutHints(t[i])
		}
	}
	return v
}

// iacTypes describes this server, and with a project what that project may use.
func (s *Server) iacTypes(ctx context.Context, p *auth.Principal, projectID string) (*ts.Input, error) {
	in := &ts.Input{Version: s.version, Project: projectID, Kinds: iacKinds()}
	chain := config.Chain{{Scope: config.ScopeInstance}}
	if projectID != "" {
		var project *domain.Project
		err := s.st.Read(ctx, func(ops store.Ops) error {
			run, err := s.iacScope(ctx, ops, p, projectID)
			if err == nil {
				project = run.project
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		chain = append(chain, config.Ref{Scope: config.ScopeWorkspace, ID: project.WorkspaceID}, config.Ref{Scope: config.ScopeProject, ID: project.ID})
		if in.Components, err = s.iacComponents(ctx, project); err != nil {
			return nil, err
		}
	}
	if setTemplatesEnabled.Get(s.cfg, chain) {
		c, err := catalogOrFail()
		if err != nil {
			return nil, err
		}
		for _, d := range c.Databases() {
			if t, ok := s.iacTemplate(d.Template, chain); ok {
				in.Templates = append(in.Templates, t)
			}
		}
	}
	return in, nil
}

// iacComponentKinds are the component kinds a binding can name (domain.BindingAspects).
var iacComponentKinds = []string{"c", "b", "bc", "n", "e", "f", "s", "v", "g"}

// iacComponents lists the enabled instances the project may use. Grants to
// single people do not count, so everyone in the project gets the same file.
func (s *Server) iacComponents(ctx context.Context, project *domain.Project) ([]ts.Component, error) {
	recs, err := s.st.ListComponentInstances(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []ts.Component
	var ids []string
	add := func(id, kind, component, name string, enabled bool) {
		if enabled && slices.Contains(iacComponentKinds, kind) {
			out = append(out, ts.Component{ID: id, Component: component, Name: name})
			ids = append(ids, id)
		}
	}
	for _, r := range recs {
		add(r.ID, r.Kind, r.Component, r.Name, r.Enabled)
	}
	for _, v := range s.agentViews(ctx, recs) {
		add(v.ID, v.Kind, v.Component, v.Name, v.Enabled)
	}
	grants, err := s.st.ListComponentGrants(ctx, ids...)
	if err != nil {
		return nil, err
	}
	by := map[string][]*domain.ComponentGrant{}
	for _, g := range grants {
		by[g.InstanceID] = append(by[g.InstanceID], g)
	}
	out = slices.DeleteFunc(out, func(c ts.Component) bool { return !teams.Allowed(by[c.ID], project.WorkspaceID, project.ID, "") })
	slices.SortFunc(out, func(a, b ts.Component) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// iacTemplate is a database template with its defaults, when it is one
// database and its volumes: what a single database() call can stand for.
func (s *Server) iacTemplate(t *templates.Template, chain config.Chain) (ts.Template, bool) {
	const name = "kild-template-name"
	if slices.ContainsFunc(t.Inputs, func(i templates.Input) bool { return len(i.Sources) > 0 }) { // options from the internet
		return ts.Template{}, false
	}
	plan, err := s.render(t, &DeployTemplateInput{Name: name}, nil, chain)
	if err != nil || len(plan.Resources) == 0 {
		return ts.Template{}, false
	}
	db := plan.Resources[0]
	if db.Kind != domain.KindDatabase || db.Image == "" || len(db.Files) > 0 || len(db.Domains) > 0 {
		return ts.Template{}, false
	}
	out := ts.Template{ID: t.ID, Title: t.Title, Image: db.Image, Config: db.Config, Variables: map[string]iac.Var{}, Meta: mustJSON(db.Meta)}
	if db.Icon != (domain.Icon{}) {
		out.Icon = &db.Icon
	}
	for k, v := range db.Variables {
		if strings.Contains(v, name) { // refers to itself by name, which is the file's to choose
			return ts.Template{}, false
		}
		out.Variables[k] = iac.Var{Value: v, Secret: slices.ContainsFunc(vars.Parse(v), func(r vars.Ref) bool { return r.Func != "" })}
	}
	paths := map[string]string{}
	for _, m := range db.Mounts {
		paths[m.Volume] = m.Path
	}
	for _, v := range plan.Resources[1:] {
		suffix, ok := strings.CutPrefix(v.Name, name+"-")
		if v.Kind != domain.KindVolume || !ok || paths[v.Key] == "" {
			return ts.Template{}, false
		}
		out.Volumes = append(out.Volumes, ts.TemplateVolume{Name: suffix, MountPath: paths[v.Key], Config: v.Config})
	}
	return out, true
}
