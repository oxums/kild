package api

// Templates (docs/templates.md, D23): the bundled gallery, rendering a
// template into a plan, staging it (also how a pasted Compose file is
// imported), .env import and connecting a service to a database. Everything
// stages into the caller's draft; nothing runs until the changeset is applied.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/templates"
	"github.com/oxums/kild/core/vars"
	bundled "github.com/oxums/kild/templates"
)

var (
	setTemplateVolumeSize = config.NewInt("templates.volume.size", 5<<30,
		config.Desc("Template volume size", "Size of a volume a template creates when the template names none."),
		config.UnitOf("bytes"), config.Range(256<<20, 2048<<30), config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.IsAdvanced())
	_ = config.NewString("templates.versions.valkey", "8, 9, 7.2", // read by name: valkey.yaml's VERSION input
		config.Desc("Valkey versions", "Versions offered when adding Valkey, newest first; the first is the default."), config.IsAdvanced())
	_ = config.NewString("templates.versions.clickhouse", "26.8, 26.9, 25.8", // read by name: clickhouse.yaml's VERSION input
		config.Desc("ClickHouse versions", "Versions offered when adding ClickHouse, the default first (x.3 and x.8 are long-term support)."), config.IsAdvanced())
	_ = config.NewString("templates.versions.libsql", "v0.24.33", // read by name: libsql.yaml's VERSION input
		config.Desc("libSQL versions", "libsql-server tags offered when adding libSQL, the default first."), config.IsAdvanced())
	setTemplatesEnabled = config.NewBool("templates.gallery.enabled", true,
		config.Desc("Template gallery", "Offer the bundled templates. Off: only Compose files you paste can be deployed."), config.In(config.ScopeInstance, config.ScopeWorkspace), config.IsAdvanced())
)

// bundledCatalog is the gallery, loaded once (bundled templates are checked by the tests).
var bundledCatalog = sync.OnceValues(func() (*templates.Catalog, error) { return templates.NewCatalog(bundled.FS) })

func catalogOrFail() (*templates.Catalog, error) {
	c, err := bundledCatalog()
	if err != nil {
		return nil, problem(http.StatusInternalServerError, "templates_broken", "Bundled templates didn't load", err.Error()+". This is a bug in this build: report it with `kild doctor --bundle`.")
	}
	return c, nil
}

// TemplateView is a template as the gallery shows it: inputs carry their resolved options.
type TemplateView struct {
	templates.Template
	Unavailable string `json:"unavailable,omitempty" doc:"Why it cannot run on the machines there are: an image without a build for them."`
}

func (s *Server) templateView(t *templates.Template, chain config.Chain, withSource bool) TemplateView {
	v := TemplateView{Template: *t}
	v.Inputs = make([]templates.Input, len(t.Inputs))
	for i, in := range t.Inputs {
		if opts := s.inputOptions(in, chain); len(opts) > 0 {
			in.Options = opts
			in.Default = opts[0] // the setting lists newest first; the first is the default
		}
		v.Inputs[i] = in
	}
	if !withSource {
		v.Source = ""
	}
	return v
}

// inputOptions reads an input's options from its config entry ("17, 16, 15").
func (s *Server) inputOptions(in templates.Input, chain config.Chain) []string {
	if in.Setting == "" {
		return nil
	}
	if _, ok := config.Lookup(in.Setting); !ok {
		return nil
	}
	raw, _ := s.cfg.Resolve(in.Setting, chain).Value.(string)
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// DeployTemplateInput is a template (bundled by id, or a Compose file) and its values.
type DeployTemplateInput struct {
	TemplateID string              `json:"templateId,omitempty" doc:"A bundled template's id (GET /v1/templates). Give this or source."`
	Source     string              `json:"source,omitempty" maxLength:"1048576" doc:"A template or plain Compose file (YAML): this is how a Compose file is imported."`
	Values     map[string]string   `json:"values,omitempty" doc:"Input values by name; missing ones take their defaults."`
	EnvFiles   map[string]string   `json:"envFiles,omitempty" doc:"Files by name: .env feeds ${VAR} interpolation, and each env_file a service names is read from here." maxProperties:"50"`
	Name       string              `json:"name,omitempty" maxLength:"100" doc:"Name of the first service (quick add)."`
	Skip       []string            `json:"skip,omitempty" doc:"Service keys to leave out."`
	Position   *Position           `json:"position,omitempty" doc:"Canvas position of the first service; the others follow to its right."`
	Positions  map[string]Position `json:"positions,omitempty" doc:"Canvas positions by service key (wins over position)."`
	ConnectTo  string              `json:"connectTo,omitempty" doc:"A resource id: it gets the first service's connection variables (DATABASE_URL…), which draws the wire."`
	Format     string              `json:"format,omitempty" enum:"auto,compose,coolify,dokploy," doc:"What source is. auto (default): a Coolify template when it uses Coolify's SERVICE_* variables, Dokploy when dokployConfig is given, else Compose or a Kild template."`
	Dokploy    string              `json:"dokployConfig,omitempty" maxLength:"1048576" doc:"A Dokploy blueprint's template.toml; source is its docker-compose.yml. Its variables are generated now, its env becomes .env and its mounts files."`

	notes []string // from converting a Coolify or Dokploy template, shown with the plan
}

// StagedTemplate is what deploying a template staged.
type StagedTemplate struct {
	Plan      *templates.Plan   `json:"plan"`
	IDs       map[string]string `json:"ids" doc:"Resource id by plan key."`
	Connected []ConnectedVar    `json:"connected,omitempty" doc:"Variables staged on connectTo."`
	Changeset *ChangesetView    `json:"changeset"`
}

// ConnectedVar is one variable connecting a service to another.
type ConnectedVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func (s *Server) loadTemplate(in *DeployTemplateInput, chain config.Chain) (*templates.Template, error) {
	switch {
	case in.TemplateID != "" && in.Source != "":
		return nil, fmt.Errorf("%w: give templateId or source, not both", store.ErrInvalid)
	case in.TemplateID != "":
		if !setTemplatesEnabled.Get(s.cfg, chain) {
			return nil, problem(http.StatusForbidden, "templates_disabled", "The template gallery is off", "An admin turned off templates.gallery.enabled. Paste a Compose file instead, or ask them to turn it on in Settings › Instance.")
		}
		c, err := catalogOrFail()
		if err != nil {
			return nil, err
		}
		t := c.Get(in.TemplateID)
		if t == nil {
			return nil, fmt.Errorf("template %q: %w (GET /v1/templates lists them)", in.TemplateID, store.ErrNotFound)
		}
		return t, nil
	case strings.TrimSpace(in.Source) != "":
		src, err := convertSource(in)
		if err != nil {
			return nil, problem(http.StatusUnprocessableEntity, "template_invalid", "That file can't be imported", err.Error())
		}
		t, err := templates.Load(src, "compose")
		if err != nil {
			return nil, problem(http.StatusUnprocessableEntity, "template_invalid", "That file can't be imported", err.Error())
		}
		if max := config.UIAddMaxCompose.Get(s.cfg, chain); len(t.Services)-len(in.Skip) > max {
			return nil, problem(http.StatusUnprocessableEntity, "too_many_services", "Too many services",
				fmt.Sprintf("That's %d services; one import adds at most %d (ui.add.compose_max_services). Leave some out with skip, or raise the limit.", len(t.Services)-len(in.Skip), max))
		}
		return t, nil
	}
	return nil, fmt.Errorf("%w: give templateId (a bundled template) or source (a Compose file)", store.ErrInvalid)
}

// convertSource turns a Coolify or Dokploy template into Kild's format (the
// Dokploy files join in.EnvFiles, the template's .env lines before the user's).
func convertSource(in *DeployTemplateInput) ([]byte, error) {
	src := []byte(in.Source)
	auto := in.Format == "" || in.Format == "auto"
	switch {
	case in.Format == "dokploy" || auto && strings.TrimSpace(in.Dokploy) != "":
		out, files, notes, err := templates.FromDokploy(src, []byte(in.Dokploy), "dokploy-import")
		if err != nil {
			return nil, fmt.Errorf("reading the Dokploy template: %w", err)
		}
		if in.EnvFiles == nil {
			in.EnvFiles = map[string]string{}
		}
		for k, v := range files {
			if k == ".env" {
				in.EnvFiles[k] = v + in.EnvFiles[k]
			} else if _, given := in.EnvFiles[k]; !given {
				in.EnvFiles[k] = v
			}
		}
		in.notes = notes
		return out, nil
	case in.Format == "coolify" || auto && templates.IsCoolify(src):
		out, notes, err := templates.FromCoolify(src, "coolify-import")
		if err != nil {
			return nil, fmt.Errorf("reading the Coolify template: %w", err)
		}
		in.notes = notes
		return out, nil
	}
	return src, nil
}

// render renders in against doc's names.
func (s *Server) render(t *templates.Template, in *DeployTemplateInput, doc *domain.Document, chain config.Chain) (*templates.Plan, error) {
	return s.renderWith(context.Background(), t, in, doc, chain)
}

// renderWith renders in against doc's names; ctx bounds fetching input
// options (sources), and the plan's domains get their hosts (planDomains).
func (s *Server) renderWith(ctx context.Context, t *templates.Template, in *DeployTemplateInput, doc *domain.Document, chain config.Chain) (*templates.Plan, error) {
	c, err := catalogOrFail()
	if err != nil {
		return nil, err
	}
	var taken []string
	if doc != nil {
		for _, r := range doc.Resources {
			if r != nil {
				taken = append(taken, r.Name)
			}
		}
	}
	p, err := templates.Render(t, templates.RenderInput{Values: in.Values, EnvFiles: in.EnvFiles, Taken: taken, Name: in.Name, Skip: in.Skip,
		VolumeSize: int64(setTemplateVolumeSize.Get(s.cfg, chain)), Adopt: c.Adopt,
		Options: s.optionsFunc(ctx, chain, c.Get(t.ID) == t)}) // the catalog's own copy: a bundled template, trusted to fetch any public host
	if err != nil {
		return nil, problem(http.StatusUnprocessableEntity, "template_invalid", "The template can't be rendered", err.Error())
	}
	if err := s.planDomains(p, chain); err != nil {
		return nil, err
	}
	if err := s.planGPUs(p, chain); err != nil { // ops_gpu.go, D381
		return nil, err
	}
	p.Notes = append(in.notes, p.Notes...)
	return p, nil
}

// envChain is the config chain of an environment, workspace included (one project read).
func (s *Server) envChain(ctx context.Context, e *domain.Environment) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if pr, err := s.st.GetProject(ctx, e.ProjectID); err == nil && pr.WorkspaceID != "" {
		c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: pr.WorkspaceID})
	}
	return append(c, config.Ref{Scope: config.ScopeProject, ID: e.ProjectID}, config.Ref{Scope: config.ScopeEnvironment, ID: e.ID})
}

func (s *Server) registerTemplates() {
	tags := []string{"Templates"}

	type listIn struct {
		Category string `query:"category" doc:"Only this category (database, starter, tool)."`
		Q        string `query:"q" doc:"Words that must appear in the title, description or tags."`
		QuickAdd bool   `query:"quickAdd" doc:"Only the Add menu's quick-add databases."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-templates", Method: http.MethodGet, Path: "/v1/templates", Tags: tags,
		Summary: "Template gallery", Description: "The bundled templates, quick-add databases first. Each lists its inputs (options resolved from config) and services. Source is left out; GET /v1/templates/{id} has it."},
		func(ctx context.Context, in *listIn) (*struct{ Body []TemplateView }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			out := []TemplateView{}
			chain := config.Chain{{Scope: config.ScopeInstance}}
			if !setTemplatesEnabled.Get(s.cfg, chain) {
				return &struct{ Body []TemplateView }{out}, nil
			}
			c, err := catalogOrFail()
			if err != nil {
				return nil, err
			}
			words := strings.Fields(strings.ToLower(in.Q))
			unavailable := s.templateUnavailable(ctx)
			for _, t := range c.List() {
				if in.Category != "" && t.Category != in.Category || in.QuickAdd && !t.QuickAdd {
					continue
				}
				hay := strings.ToLower(t.ID + " " + t.Title + " " + t.Description + " " + strings.Join(t.Tags, " "))
				if slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(hay, w) }) {
					continue
				}
				v := s.templateView(t, chain, false)
				v.Unavailable = unavailable(t)
				out = append(out, v)
			}
			// What cannot run here comes last; the rest keeps the gallery's order.
			slices.SortStableFunc(out, func(a, b TemplateView) int { return lastIf(a.Unavailable != "", b.Unavailable != "") })
			return &struct{ Body []TemplateView }{out}, nil
		})

	type getIn struct {
		ID string `path:"id" doc:"Template id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-template", Method: http.MethodGet, Path: "/v1/templates/{id}", Tags: tags,
		Summary: "One template, with its source"},
		func(ctx context.Context, in *getIn) (*struct{ Body TemplateView }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			c, err := catalogOrFail()
			if err != nil {
				return nil, err
			}
			t := c.Get(in.ID)
			if t == nil {
				return nil, s.fail(fmt.Errorf("template %q: %w", in.ID, store.ErrNotFound))
			}
			v := s.templateView(t, config.Chain{{Scope: config.ScopeInstance}}, true)
			v.Unavailable = s.templateUnavailable(ctx)(t)
			return &struct{ Body TemplateView }{v}, nil
		})
	s.registerTemplateOptions() // POST /v1/templates/options (ops_templates_inputs.go)

	type renderIn struct {
		ID   string `path:"id" doc:"Environment id: names already used there are avoided."`
		Body DeployTemplateInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "render-template", Method: http.MethodPost, Path: "/v1/environments/{id}/templates/render", Tags: tags,
		Summary: "Preview a template or Compose import", Description: "What deploying it would stage: resources, variables (secrets still as ${{ secret(n) }}), volumes and notes on what isn't carried over. Changes nothing."},
		func(ctx context.Context, in *renderIn) (*struct{ Body *templates.Plan }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := s.envChain(ctx, e)
			t, err := s.loadTemplate(&in.Body, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			plan, err := s.renderWith(ctx, t, &in.Body, doc, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *templates.Plan }{plan}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "deploy-template", Method: http.MethodPost, Path: "/v1/environments/{id}/templates/deploy", Tags: tags,
		Summary: "Stage a template or Compose import",
		Description: "Renders the template (a bundled one by templateId, or any Compose file as source) and stages every resource, volume, variable and attachment in your draft, in one step. " +
			"${{ secret(n) }} values are generated now. With connectTo, that resource also gets the first service's connection variables. Apply the changeset to deploy."},
		func(ctx context.Context, in *renderIn) (*struct{ Body StagedTemplate }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := s.envChain(ctx, e)
			t, err := s.loadTemplate(&in.Body, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			plan, err := s.renderWith(ctx, t, &in.Body, doc, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, r := range plan.Resources {
				if r.Kind == domain.KindDatabase {
					if err := s.dbQuotaFull(ctx, pr, "Adding the database "+r.Name); err != nil {
						return nil, s.fail(err)
					}
					break
				}
			}
			out, err := s.stagePlan(ctx, p, e, plan, &in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body StagedTemplate }{*out}, nil
		})

	type envImportIn struct {
		ID   string `path:"id" doc:"Environment id."`
		Body struct {
			Content    string   `json:"content" maxLength:"1048576" doc:"The .env file."`
			ResourceID string   `json:"resourceId,omitempty" doc:"The resource to add the variables to; empty: the environment's shared variables."`
			Sealed     []string `json:"sealed,omitempty" doc:"Names to store sealed (write-only, encrypted)."`
			Overwrite  bool     `json:"overwrite,omitempty" doc:"Replace variables that already exist; false leaves them and lists them in skipped."`
		}
	}
	type envImportOut struct {
		Body struct {
			Added     []string       `json:"added"`
			Updated   []string       `json:"updated"`
			Skipped   []string       `json:"skipped" doc:"Already set, left alone (overwrite false)."`
			Changeset *ChangesetView `json:"changeset,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "import-env", Method: http.MethodPost, Path: "/v1/environments/{id}/variables/import", Tags: []string{"Variables"},
		Summary: "Import a .env file", Description: "Parses it the way Compose does (comments, export, quotes, multi-line values, ${VAR} expansion) and stages the variables on a resource or as shared variables."},
		func(ctx context.Context, in *envImportIn) (*envImportOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			vs, err := templates.ParseDotenv(in.Body.Content, nil)
			if err != nil {
				return nil, s.fail(problem(http.StatusUnprocessableEntity, "dotenv_invalid", "That .env file can't be read", err.Error()+". Fix that line and import again."))
			}
			out := &envImportOut{}
			out.Body.Added, out.Body.Updated, out.Body.Skipped = []string{}, []string{}, []string{}
			if len(vs) == 0 {
				return nil, s.fail(problem(http.StatusUnprocessableEntity, "dotenv_empty", "No variables in that file", "A .env file has one NAME=value per line."))
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			have := doc.SharedVariables
			if in.Body.ResourceID != "" {
				r := doc.Resources[in.Body.ResourceID]
				if r == nil {
					return nil, s.fail(fmt.Errorf("resource %s: %w", in.Body.ResourceID, store.ErrNotFound))
				}
				have = r.Variables
			}
			seal := map[string]bool{}
			for _, n := range in.Body.Sealed {
				seal[n] = true
			}
			plain, sealed, shared := map[string]*string{}, map[string]*string{}, map[string]*SharedVariableInput{}
			for _, v := range vs {
				if _, exists := have[v.Name]; exists {
					if !in.Body.Overwrite {
						out.Body.Skipped = append(out.Body.Skipped, v.Name)
						continue
					}
					out.Body.Updated = append(out.Body.Updated, v.Name)
				} else {
					out.Body.Added = append(out.Body.Added, v.Name)
				}
				val := v.Value
				switch {
				case in.Body.ResourceID == "":
					shared[v.Name] = &SharedVariableInput{Value: val, Sealed: seal[v.Name]}
				case seal[v.Name]:
					sealed[v.Name] = &val
				default:
					plain[v.Name] = &val
				}
			}
			if len(out.Body.Added)+len(out.Body.Updated) == 0 {
				return out, nil
			}
			ch := &changeIn{ID: e.ID}
			if in.Body.ResourceID == "" {
				ch.Body.Op, ch.Body.Shared = "shared", shared
			} else {
				ch.Body.Op, ch.Body.ResourceID = "update", in.Body.ResourceID
				ch.Body.Patch = &ResourcePatch{Variables: plain, SealedVariables: sealed}
			}
			cs, err := s.stage(ctx, p, e, ch)
			if err != nil {
				return nil, s.fail(err)
			}
			out.Body.Changeset = cs
			return out, nil
		})

	type connectIn struct {
		ID   string `path:"id" doc:"Environment id."`
		Body struct {
			From      string            `json:"from" doc:"The database (or any resource that exports variables); may be staged, not yet deployed."`
			To        string            `json:"to" doc:"The resource that gets the variables."`
			Variables map[string]string `json:"variables,omitempty" doc:"Variable name on the target → exported key; default: the template's connect list (DATABASE_URL…), renamed when the target already uses the name."`
		}
	}
	type connectOut struct {
		Body struct {
			Variables []ConnectedVar `json:"variables"`
			Changeset *ChangesetView `json:"changeset"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "connect-resources", Method: http.MethodPost, Path: "/v1/environments/{id}/connect", Tags: []string{"Variables"},
		Summary:     "Connect a service to a database",
		Description: "Stages reference variables on to, e.g. DATABASE_URL=${{ Postgres.DATABASE_URL }}. The reference is what draws the wire on the canvas (D42); there is no other link to remove: delete the variable to disconnect."},
		func(ctx context.Context, in *connectIn) (*connectOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			src, dst := doc.Resources[in.Body.From], doc.Resources[in.Body.To]
			if src == nil || dst == nil {
				return nil, s.fail(fmt.Errorf("%w: both resources must exist in this environment (your draft included)", store.ErrNotFound))
			}
			if in.Body.From == in.Body.To {
				return nil, s.fail(fmt.Errorf("%w: a resource can't connect to itself", store.ErrInvalid))
			}
			cv, err := connectVars(src, dst, in.Body.Variables)
			if err != nil {
				return nil, s.fail(err)
			}
			patch := &ResourcePatch{Variables: map[string]*string{}}
			for _, v := range cv {
				patch.Variables[v.Name] = &v.Value
			}
			ch := &changeIn{ID: e.ID}
			ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", in.Body.To, patch
			cs, err := s.stage(ctx, p, e, ch)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &connectOut{}
			out.Body.Variables, out.Body.Changeset = cv, cs
			return out, nil
		})
}

// draftOrHead is the caller's draft document, or the head when there is none.
func (s *Server) draftOrHead(ctx context.Context, p *auth.Principal, e *domain.Environment) (*domain.Document, error) {
	if cs, err := myDraft(ctx, s.st, p, e.ID); err == nil && cs != nil {
		if d, _, err := s.st.DraftDocument(ctx, cs.ID); err == nil {
			return d, nil
		}
	}
	head, err := s.st.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	return head.Document, nil
}

// templateMeta reads spec.template of a resource (nil when it has none).
func templateMeta(r *domain.Resource) *templates.Meta {
	var sp struct {
		Template *templates.Meta `json:"template"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &sp) // a malformed spec reads as no template, like everywhere
	}
	return sp.Template
}

// connectKeys is what a resource offers a connected service: its template's
// connect list, else the URL it exports (DATABASE_URL first, as the variables
// tab's connect suggestions do).
func connectKeys(r *domain.Resource) []string {
	if m := templateMeta(r); m != nil && len(m.Connect) > 0 {
		return m.Connect
	}
	var urls []string
	for k := range vars.Exports(r) {
		urls = append(urls, k)
	}
	if r.Kind == domain.KindDatabase { // a service's own *_URL is usually a reference to something else
		for k := range r.Variables {
			urls = append(urls, k)
		}
	}
	urls = slices.DeleteFunc(urls, func(k string) bool { return !strings.HasSuffix(k, "_URL") || strings.Contains(k, "PUBLIC") })
	sort.Strings(urls)
	if i := slices.Index(urls, "DATABASE_URL"); i > 0 {
		urls = append([]string{"DATABASE_URL"}, slices.Delete(urls, i, i+1)...)
	}
	if len(urls) > 1 {
		urls = urls[:1]
	}
	return urls
}

var notIdent = regexp.MustCompile(`[^A-Z0-9]+`)

// connectVars is the variables that connect dst to src: NAME=${{ Src.KEY }}.
// A name dst already uses for something else gets src's name as a prefix
// (a second Postgres becomes ORDERS_DB_DATABASE_URL).
func connectVars(src, dst *domain.Resource, explicit map[string]string) ([]ConnectedVar, error) {
	want := map[string]string{} // variable name → exported key
	if len(explicit) > 0 {
		maps.Copy(want, explicit)
	} else {
		keys := connectKeys(src)
		if len(keys) == 0 {
			return nil, problem(http.StatusUnprocessableEntity, "nothing_to_connect", "Nothing to connect to",
				fmt.Sprintf("%s exports no connection variable (like DATABASE_URL). Add one to its variables, or reference any of them by hand: ${{ %s.NAME }}.", src.Name, src.Name))
		}
		prefix := strings.Trim(notIdent.ReplaceAllString(strings.ToUpper(src.Name), "_"), "_")
		for _, k := range keys {
			name := k
			if v, used := dst.Variables[k]; used && !strings.Contains(v.Value, "${{ "+src.Name+".") {
				name = prefix + "_" + k
			}
			want[name] = k
		}
	}
	out := make([]ConnectedVar, 0, len(want))
	for name, key := range want {
		if err := vars.ValidateName(name); err != nil {
			return nil, err
		}
		out = append(out, ConnectedVar{Name: name, Value: "${{ " + src.Name + "." + key + " }}"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// stagePlan stages a rendered plan into the caller's draft in one transaction:
// every resource (with spec.template), then variables and attachments through
// the same checks as single edits, then connectTo's variables.
func (s *Server) stagePlan(ctx context.Context, p *auth.Principal, e *domain.Environment, plan *templates.Plan, in *DeployTemplateInput) (*StagedTemplate, error) {
	out := &StagedTemplate{Plan: plan, IDs: map[string]string{}}
	chain := s.envChain(ctx, e)
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		place := in
		if in.Position == nil && len(in.Positions) == 0 { // no place given (the assistant, the API): a new row under what is there, never on top of it
			layout, err := tx.Layout(ctx, e.ProjectID)
			if err != nil {
				return err
			}
			cp := *in
			at := belowLayout(layout, config.UICanvasNodeHeight.Get(s.cfg, chain), config.UICanvasLayoutGapY.Get(s.cfg, chain))
			cp.Position = &at
			place = &cp
		}
		positions := planPositions(plan, place, config.UICanvasNodeWidth.Get(s.cfg, chain), config.UICanvasLayoutGapX.Get(s.cfg, chain))
		cs, err := tx.OpenChangeset(ctx, e.ID, p.User.ID)
		if err != nil {
			return err
		}
		draft, _, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		if in.ConnectTo != "" && draft.Resources[in.ConnectTo] == nil {
			return fmt.Errorf("connectTo %s: %w", in.ConnectTo, store.ErrNotFound)
		}
		pos := map[string]domain.Position{}
		for ri, r := range plan.Resources {
			id := domain.NewID(domain.PrefixResource)
			if err := uniqueName(draft, r.Name, ""); err != nil {
				return err
			}
			cfg := defaultConfig(r.Kind)
			maps.Copy(cfg, r.Config)
			if len(r.Domains) > 0 { // the Domains settings' path: config.domains, public ports from the pool
				cfg["domains"] = domainConfig(r.Domains, r.Variables["PORT"])
				if err := s.preparePorts(ctx, tx, e, draft, id, &ResourcePatch{Config: cfg}); err != nil {
					return fmt.Errorf("%s: %w", r.Name, err)
				}
				for i, raw := range cfg["domains"].([]any) {
					switch pp := raw.(map[string]any)["publicPort"].(type) { // preparePorts stores an int; a stored config a float64
					case int:
						plan.Resources[ri].Domains[i].PublicPort = pp
					case float64:
						plan.Resources[ri].Domains[i].PublicPort = int(pp)
					}
				}
			}
			spec := map[string]any{"config": cfg}
			switch {
			case r.Git != nil: // built by the deploy pipeline (core/build.ResolveSource: a source provider, else an anonymous clone)
				spec["source"] = SourceView{Repo: r.Git.Repo, Branch: r.Git.Ref}
			case r.Image != "":
				spec["source"] = SourceView{Image: r.Image}
			}
			if r.Meta != nil {
				spec["template"] = r.Meta
			}
			res := &domain.Resource{Kind: r.Kind, Name: r.Name, Icon: r.Icon, Group: r.Group, Spec: mustJSON(spec)}
			if cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: id, Op: domain.PatchPut, Value: mustJSON(res)}); err != nil {
				return err
			}
			draft.Resources[id] = res
			out.IDs[r.Key] = id
			if at, ok := positions[r.Key]; ok {
				pos[id] = domain.Position{X: at.X, Y: at.Y}
			}
		}
		if len(pos) > 0 {
			if err := tx.SetPositions(ctx, e.ProjectID, pos); err != nil {
				return err
			}
		}
		for _, r := range plan.Resources {
			id := out.IDs[r.Key]
			rp := &ResourcePatch{}
			if len(r.Variables) > 0 {
				rp.Variables = map[string]*string{}
				for k, v := range r.Variables {
					rp.Variables[k] = &v
				}
			}
			for _, m := range r.Mounts {
				rp.Volumes = append(rp.Volumes, VolumeMount{Volume: out.IDs[m.Volume], MountPath: m.Path})
			}
			if len(r.Files) > 0 {
				files := make([]FileMountInput, len(r.Files))
				for i, f := range r.Files {
					files[i] = FileMountInput{Path: f.Path, Content: &f.Content}
				}
				rp.Files = &files
			}
			if len(r.Conditions) > 0 { // start order (core/gates), from depends_on
				deps := []domain.Dependency{}
				for _, k := range r.DependsOn {
					if c, ok := r.Conditions[k]; ok && out.IDs[k] != "" {
						deps = append(deps, domain.Dependency{Service: out.IDs[k], Condition: c})
					}
				}
				rp.DependsOn = &deps
			}
			if rp.Variables == nil && rp.Volumes == nil && rp.Files == nil && rp.DependsOn == nil {
				continue
			}
			if err := s.prepareVariables(ctx, tx, e, id, rp); err != nil {
				return fmt.Errorf("%s: %w", r.Name, err)
			}
			if err := s.prepareFiles(ctx, tx, e, draft, id, rp); err != nil {
				return fmt.Errorf("%s: %w", r.Name, err)
			}
			mp, err := mergePatchOf(draft, id, draft.Resources[id], rp, s.serviceVolumeLimit(e), s.usedFn(e.ID))
			if err != nil {
				return err
			}
			if cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: id, Op: domain.PatchUpdate, Value: mustJSON(mp)}); err != nil {
				return err
			}
			if draft, _, err = tx.DraftDocument(ctx, cs.ID); err != nil {
				return err
			}
		}
		if path := vars.Cycle(draft); path != nil {
			return fmt.Errorf("%w: the template's variable references form a cycle: %s", store.ErrInvalid, strings.Join(path, " → "))
		}
		if in.ConnectTo != "" && len(plan.Resources) > 0 {
			first := draft.Resources[out.IDs[plan.Resources[0].Key]]
			cv, err := connectVars(first, draft.Resources[in.ConnectTo], nil)
			if err != nil {
				return err
			}
			rp := &ResourcePatch{Variables: map[string]*string{}}
			for _, v := range cv {
				rp.Variables[v.Name] = &v.Value
			}
			mp, err := mergePatchOf(draft, in.ConnectTo, draft.Resources[in.ConnectTo], rp, s.serviceVolumeLimit(e), s.usedFn(e.ID))
			if err != nil {
				return err
			}
			if cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: in.ConnectTo, Op: domain.PatchUpdate, Value: mustJSON(mp)}); err != nil {
				return err
			}
			out.Connected = cv
		}
		out.Changeset, err = s.publishDraft(ctx, tx, e, cs)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// belowLayout is where a new row goes: left-aligned with the canvas, one row
// gap under its lowest card (the origin on an empty canvas).
func belowLayout(layout map[string]domain.Position, height, gap int) Position {
	if len(layout) == 0 {
		return Position{}
	}
	first := true
	var at Position
	for _, p := range layout {
		if first || p.X < at.X {
			at.X = p.X
		}
		if first || p.Y > at.Y {
			at.Y = p.Y
		}
		first = false
	}
	at.Y += float64(height + gap)
	return at
}

// planPositions places the plan's services: explicit positions win; else the
// first at position and the rest to its right in dependency order. Volumes
// are attached (drawn as tabs) and need none.
func planPositions(plan *templates.Plan, in *DeployTemplateInput, width, gap int) map[string]Position {
	out := map[string]Position{}
	if len(in.Positions) > 0 {
		return in.Positions
	}
	if in.Position == nil {
		return out
	}
	col := 0
	for _, r := range plan.Resources {
		if r.Kind == domain.KindVolume {
			continue
		}
		out[r.Key] = Position{X: in.Position.X + float64(col*(width+gap)), Y: in.Position.Y}
		col++
	}
	return out
}
