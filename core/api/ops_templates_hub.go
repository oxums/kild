package api

// The template hub (D215, D287, D288): one list for the hub page (the bundled
// index plus the workspace templates the caller can see, each validated as it
// is listed: a broken one is shown broken, with what, why and fix, never a
// failed page) and the workspace's private templates (records of kind
// template.private, capped in number and size).

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/templates"
	bundled "github.com/lu2000luk/kild/templates"
)

// kindPrivateTemplate is a workspace's own template (D288).
const kindPrivateTemplate = "template.private"

var (
	// templatesFlag turns workspace templates and "Save as template" on or off (flags.templates).
	templatesFlag = flags.Define("templates", true, flags.Beta, "Template hub and export",
		"Workspace templates in the hub and Save as template (export an environment as a template). The bundled gallery follows templates.gallery.enabled.")
	setPrivateMax = config.NewInt("templates.private.max", 100,
		config.Desc("Workspace templates", "Most templates one workspace may save. Delete some to save more."),
		config.Range(1, 10000), config.In(config.ScopeInstance, config.ScopeWorkspace), config.IsAdvanced())
	setPrivateMaxBytes = config.NewInt("templates.private.max_bytes", 256<<10,
		config.Desc("Workspace template size", "Largest template file a workspace may save."),
		config.UnitOf("bytes"), config.Range(1<<10, templates.MaxSize), config.In(config.ScopeInstance, config.ScopeWorkspace), config.IsAdvanced())
)

// privateMu makes a save's look at the ids there and its write one step: two saves of one id never both find it free.
var privateMu sync.Mutex

// bundledIndex is templates/index.json, decoded once.
var bundledIndex = sync.OnceValues(func() ([]templates.IndexEntry, error) { return templates.ReadIndex(bundled.Index) })

// TemplateBroken says why a template can't be used: what, why and the fix.
type TemplateBroken struct {
	What string `json:"what"`
	Why  string `json:"why"`
	Fix  string `json:"fix"`
}

// TemplateHubEntry is one card of the hub.
type TemplateHubEntry struct {
	templates.IndexEntry
	Private       bool            `json:"private,omitempty" doc:"A workspace's own template (deploy it with its source)."`
	WorkspaceID   string          `json:"workspaceId,omitempty"`
	WorkspaceName string          `json:"workspaceName,omitempty"`
	CreatedByName string          `json:"createdByName,omitempty"`
	UpdatedAt     *time.Time      `json:"updatedAt,omitempty"`
	Size          int             `json:"size,omitempty" doc:"Private: the file's size in bytes."`
	Broken        *TemplateBroken `json:"broken,omitempty" doc:"Set when the template doesn't load: it is listed, not deployable."`
	Unavailable   string          `json:"unavailable,omitempty" doc:"Why it cannot run on the machines there are: an image without a build for them."`
}

// PrivateTemplate is a workspace's own template.
type PrivateTemplate struct {
	TemplateHubEntry
	Source string `json:"source,omitempty" doc:"The template file (only when one template is read)."`
}

// privateRecord is what a template.private record holds.
type privateRecord struct {
	ID            string `json:"id"` // the slug, unique in the workspace
	WorkspaceID   string `json:"workspaceId"`
	Title         string `json:"title"`
	Source        string `json:"source"`
	CreatedBy     string `json:"createdBy,omitempty"`
	CreatedByName string `json:"createdByName,omitempty"`
}

func privateRecordID(ws, slug string) string { return ws + "." + slug }

// privateView loads a record's template: a card, broken when it doesn't load.
func privateView(rec *store.Record, wsName string, withSource bool) PrivateTemplate {
	var pr privateRecord
	err := json.Unmarshal(rec.Data, &pr)
	if pr.ID == "" {
		_, pr.ID, _ = strings.Cut(rec.ID, ".")
	}
	at := rec.UpdatedAt
	v := PrivateTemplate{TemplateHubEntry: TemplateHubEntry{Private: true, WorkspaceID: rec.ScopeID, WorkspaceName: wsName, CreatedByName: pr.CreatedByName, UpdatedAt: &at, Size: len(pr.Source)}}
	if withSource {
		v.Source = pr.Source
	}
	if err != nil {
		v.IndexEntry = templates.IndexEntry{ID: pr.ID, Title: firstNonEmpty(pr.Title, pr.ID), Services: []templates.IndexService{}}
		v.Broken = &TemplateBroken{What: "This saved template can't be read", Why: "its record is damaged (" + err.Error() + ")", Fix: "Delete it and save the template again."}
		return v
	}
	t, err := templates.Load([]byte(pr.Source), pr.ID)
	if err != nil {
		v.IndexEntry = templates.IndexEntry{ID: pr.ID, Title: firstNonEmpty(pr.Title, pr.ID), Category: "private", Services: []templates.IndexService{}}
		v.Broken = &TemplateBroken{What: v.Title + " doesn't load", Why: err.Error(),
			Fix: "Open View source, fix what the message names (a newer Kild may read templates more strictly), and save it again; or delete it."}
		return v
	}
	v.IndexEntry = templates.Entry(t)
	v.ID, v.Title = pr.ID, firstNonEmpty(pr.Title, t.Title)
	return v
}

// memberWorkspaces are the workspaces the caller belongs to, by id.
func (s *Server) memberWorkspaces(ctx context.Context, p *auth.Principal) (map[string]*domain.Workspace, error) {
	out := map[string]*domain.Workspace{}
	pg := store.Page{Limit: 500}
	for {
		l, err := s.st.ListWorkspaces(ctx, store.WorkspaceFilter{UserID: p.User.ID}, pg)
		if err != nil {
			return nil, err
		}
		for _, w := range l.Items {
			out[w.ID] = w
		}
		if l.Next == "" {
			return out, nil
		}
		pg.After = l.Next
	}
}

func (s *Server) templatesOff(chain config.Chain) error {
	if templatesFlag.On(s.cfg, chain) {
		return nil
	}
	return problem(http.StatusNotFound, "feature_off", "Workspace templates are turned off",
		"Workspace templates and Save as template are off here. Turn them on: kild config set flags.templates true.")
}

type tplHubListIn struct {
	Workspace string `query:"workspace" doc:"Only this workspace's own templates (the bundled ones are always listed)."`
}

type tplPrivateWsIn struct {
	ID string `path:"id" doc:"Workspace id."`
}

type tplPrivateOneIn struct {
	ID  string `path:"id" doc:"Workspace id."`
	TID string `path:"tid" doc:"The template's id in the workspace."`
}

type tplPrivateSaveIn struct {
	ID   string `path:"id" doc:"Workspace id."`
	Body struct {
		Source  string `json:"source" minLength:"1" maxLength:"1048576" doc:"The template file (Compose with x-kild)."`
		Slug    string `json:"slug,omitempty" maxLength:"63" doc:"Its id in the workspace; default its x-kild.id or a slug of its title. A bundled template's id gets a my- prefix."`
		Title   string `json:"title,omitempty" maxLength:"100" doc:"Shown in the hub; default its x-kild.title."`
		OnTaken string `json:"onTaken,omitempty" enum:"rename,refuse,replace" default:"rename" doc:"When the workspace has a template with this id: rename saves a second one (-2), refuse answers 409 template_exists (a file without an id or title of its own is saved as a second one), replace changes the one there."`
	}
}

// TemplateWorkspace is a workspace that can keep templates.
type TemplateWorkspace struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	CanEdit  bool   `json:"canEdit" doc:"You may save and delete templates here."`
	MaxBytes int    `json:"maxBytes" doc:"templates.private.max_bytes for this workspace."`
}

type tplWorkspacesOut struct {
	Body struct {
		Workspaces []TemplateWorkspace `json:"workspaces" nullable:"false"`
	}
}

type tplPrivateList struct {
	Body struct {
		Templates []PrivateTemplate `json:"templates"`
		Max       int               `json:"max" doc:"templates.private.max for this workspace."`
	}
}

func (s *Server) registerTemplateHub() {
	tags := []string{"Templates"}

	huma.Register(s.api, huma.Operation{OperationID: "template-hub", Method: http.MethodGet, Path: "/v1/templates/hub", Tags: tags,
		Summary: "The template hub",
		Description: "Every card of the hub page: the bundled templates (from the generated index) and the templates of the workspaces you belong to. " +
			"Each is validated: one that doesn't load is listed with broken (what, why, fix) instead of failing the list. Search and filters run in the client."},
		func(ctx context.Context, in *tplHubListIn) (*struct{ Body []TemplateHubEntry }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := []TemplateHubEntry{}
			if setTemplatesEnabled.Get(s.cfg, config.Instance) {
				idx, err := bundledIndex()
				var broken *TemplateBroken
				cat, cerr := catalogOrFail()
				if cerr != nil || err != nil {
					broken = &TemplateBroken{What: "The bundled templates didn't load", Why: errors.Join(err, cerr).Error(), Fix: "This is a bug in this build: report it with `kild doctor --bundle`, and paste a Compose file meanwhile."}
				}
				unavailable := s.templateUnavailable(ctx)
				for _, e := range idx {
					v := TemplateHubEntry{IndexEntry: e, Broken: broken}
					if broken == nil {
						v.Unavailable = unavailable(cat.Get(e.ID))
					}
					out = append(out, v)
				}
				slices.SortStableFunc(out, func(a, b TemplateHubEntry) int { return lastIf(a.Unavailable != "", b.Unavailable != "") })
			}
			if !templatesFlag.On(s.cfg, config.Instance) {
				return &struct{ Body []TemplateHubEntry }{out}, nil
			}
			wss, err := s.memberWorkspaces(ctx, p)
			if err != nil {
				return nil, s.fail(err)
			}
			ids := []string{}
			for id := range wss {
				if (in.Workspace == "" || in.Workspace == id) && templatesFlag.On(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: id}}) {
					ids = append(ids, id)
				}
			}
			if len(ids) == 0 {
				return &struct{ Body []TemplateHubEntry }{out}, nil
			}
			slices.Sort(ids)
			recs, err := s.records(ctx, store.RecordFilter{Kind: kindPrivateTemplate, Scope: "workspace", ScopeIDs: ids})
			if err != nil {
				return nil, s.fail(err)
			}
			for _, r := range recs {
				name := ""
				if w := wss[r.ScopeID]; w != nil {
					name = w.Name
				}
				out = append(out, privateView(r, name, false).TemplateHubEntry)
			}
			return &struct{ Body []TemplateHubEntry }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-template-workspaces", Method: http.MethodGet, Path: "/v1/templates/workspaces", Tags: tags,
		Summary: "Where you can keep templates", Description: "The workspaces you belong to, by name, with whether you may save templates there and how big one may be."},
		func(ctx context.Context, _ *struct{}) (*tplWorkspacesOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.templatesOff(config.Instance); err != nil {
				return nil, err
			}
			wss, err := s.memberWorkspaces(ctx, p)
			if err != nil {
				return nil, s.fail(err)
			}
			ms, err := s.st.ListMemberships(ctx, store.MembershipFilter{UserID: p.User.ID})
			if err != nil {
				return nil, s.fail(err)
			}
			roles := map[string]domain.WorkspaceRole{}
			for _, m := range ms {
				if m.Scope == domain.MemberOfWorkspace {
					roles[m.ScopeID] = domain.WorkspaceRole(m.Role)
				}
			}
			out := &tplWorkspacesOut{}
			out.Body.Workspaces = []TemplateWorkspace{}
			for id, w := range wss {
				chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: id}}
				if !templatesFlag.On(s.cfg, chain) {
					continue
				}
				can := authz.Decide(domain.Roles{Instance: p.User.Role, Workspace: roles[id]}, p, authz.Edit, authz.Resource{Kind: authz.KindWorkspace, ID: id, WorkspaceID: id})
				out.Body.Workspaces = append(out.Body.Workspaces, TemplateWorkspace{ID: id, Name: w.Name, CanEdit: can, MaxBytes: setPrivateMaxBytes.Get(s.cfg, chain)})
			}
			slices.SortFunc(out.Body.Workspaces, func(a, b TemplateWorkspace) int {
				return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ID, b.ID))
			})
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-workspace-templates", Method: http.MethodGet, Path: "/v1/workspaces/{id}/templates", Tags: tags,
		Summary: "A workspace's own templates", Description: "Without their sources; each is validated (broken: what, why, fix)."},
		func(ctx context.Context, in *tplPrivateWsIn) (*tplPrivateList, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ws, chain, err := s.privateScope(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			recs, err := s.records(ctx, store.RecordFilter{Kind: kindPrivateTemplate, Scope: "workspace", ScopeIDs: []string{ws.ID}})
			if err != nil {
				return nil, s.fail(err)
			}
			out := &tplPrivateList{}
			out.Body.Templates = []PrivateTemplate{}
			out.Body.Max = setPrivateMax.Get(s.cfg, chain)
			for _, r := range recs {
				out.Body.Templates = append(out.Body.Templates, privateView(r, ws.Name, false))
			}
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-workspace-template", Method: http.MethodGet, Path: "/v1/workspaces/{id}/templates/{tid}", Tags: tags,
		Summary: "One workspace template, with its source"},
		func(ctx context.Context, in *tplPrivateOneIn) (*struct{ Body PrivateTemplate }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ws, _, err := s.privateScope(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			r, err := s.st.GetRecord(ctx, kindPrivateTemplate, privateRecordID(ws.ID, in.TID))
			if err != nil {
				return nil, s.fail(privateNotFound(in.TID, err))
			}
			return &struct{ Body PrivateTemplate }{privateView(r, ws.Name, true)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "save-workspace-template", Method: http.MethodPost, Path: "/v1/workspaces/{id}/templates", Tags: tags,
		Summary:     "Save a template to the workspace",
		Description: "Checks it loads, then keeps it for everyone in the workspace (Private in the hub). Its id is unique in the workspace; one equal to a bundled template's gets a my- prefix. A taken id gets -2, unless onTaken says refuse or replace. Capped by templates.private.max and templates.private.max_bytes."},
		func(ctx context.Context, in *tplPrivateSaveIn) (*struct{ Body PrivateTemplate }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ws, chain, err := s.privateScope(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, err
			}
			src := in.Body.Source
			if max := setPrivateMaxBytes.Get(s.cfg, chain); len(src) > max {
				return nil, problem(http.StatusUnprocessableEntity, "template_too_big", "That template is too big",
					fmt.Sprintf("It is %d bytes; a workspace template is at most %d (templates.private.max_bytes). Leave some services out, or ask an admin to raise the limit.", len(src), max))
			}
			t, err := templates.Load([]byte(src), "") // no fallback id: the slug then comes from the title
			if err != nil {
				return nil, problem(http.StatusUnprocessableEntity, "template_invalid", "That template doesn't load", err.Error()+". Fix it and save again.")
			}
			privateMu.Lock()
			defer privateMu.Unlock()
			recs, err := s.records(ctx, store.RecordFilter{Kind: kindPrivateTemplate, Scope: "workspace", ScopeIDs: []string{ws.ID}})
			if err != nil {
				return nil, s.fail(err)
			}
			taken := map[string]bool{}
			for _, r := range recs {
				_, slug, _ := strings.Cut(r.ID, ".")
				taken[slug] = true
			}
			want := firstNonEmpty(strings.TrimSpace(in.Body.Slug), t.ID, strings.TrimSpace(in.Body.Title), t.Title)
			title, action := firstNonEmpty(strings.TrimSpace(in.Body.Title), t.Title), "template.private.created"
			slug := privateSlug(want, taken)
			var old *store.Record
			// A file that names itself nowhere has its first service's name: another file's "web" is not the same template.
			named := in.Body.Slug != "" || t.ID != "" || in.Body.Title != "" || t.Title != t.Services[0].Name
			if in.Body.OnTaken == "refuse" && named || in.Body.OnTaken == "replace" {
				slug = privateSlug(want, nil)
				if i := slices.IndexFunc(recs, func(r *store.Record) bool { return r.ID == privateRecordID(ws.ID, slug) }); i >= 0 {
					old = recs[i]
				}
			}
			if old != nil && in.Body.OnTaken == "refuse" {
				p := problem(http.StatusConflict, "template_exists", "“"+privateView(old, ws.Name, false).Title+"” is there already",
					fmt.Sprintf("%s has a template with the id %s. Replace it (onTaken: replace), or give this file another x-kild.id.", ws.Name, slug))
				p.Errors = []*huma.ErrorDetail{{Message: "the id " + slug, Location: "x-kild.id", Value: slug}}
				return nil, p
			}
			if old != nil {
				action = "template.private.updated"
				// A title given when it was saved stays, unless the file's own title changed.
				if was := privateView(old, ws.Name, true); in.Body.Title == "" && was.Broken == nil {
					if ot, err := templates.Load([]byte(was.Source), ""); err == nil && ot.Title == t.Title {
						title = was.Title
					}
				}
			}
			if max := setPrivateMax.Get(s.cfg, chain); old == nil && len(recs) >= max {
				return nil, problem(http.StatusConflict, "limit_reached", "Too many workspace templates",
					fmt.Sprintf("%s has %d templates, the most allowed (templates.private.max). Delete one in the hub (right-click › Delete), or ask an admin to raise the limit.", ws.Name, len(recs)))
			}
			data, _ := json.Marshal(privateRecord{ID: slug, WorkspaceID: ws.ID, Title: title, Source: src, CreatedBy: p.User.ID, CreatedByName: p.User.Name})
			rec := &store.Record{Kind: kindPrivateTemplate, ID: privateRecordID(ws.ID, slug), Scope: "workspace", ScopeID: ws.ID, Data: data}
			if err := s.st.PutRecord(ctx, rec); err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: action, TargetKind: "template", TargetID: slug, TargetName: title, WorkspaceID: ws.ID, Meta: map[string]any{"bytes": len(src)}})
			return &struct{ Body PrivateTemplate }{privateView(rec, ws.Name, true)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "delete-workspace-template", Method: http.MethodDelete, Path: "/v1/workspaces/{id}/templates/{tid}", Tags: tags,
		Summary: "Delete a workspace template", Description: "Resources already deployed from it are not touched."},
		func(ctx context.Context, in *tplPrivateOneIn) (*struct{}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ws, _, err := s.privateScope(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, err
			}
			id := privateRecordID(ws.ID, in.TID)
			r, err := s.st.GetRecord(ctx, kindPrivateTemplate, id)
			if err != nil {
				return nil, s.fail(privateNotFound(in.TID, err))
			}
			if err := s.st.DeleteRecord(ctx, kindPrivateTemplate, id); err != nil {
				return nil, s.fail(err)
			}
			v := privateView(r, ws.Name, false)
			s.auditQuiet(ctx, audit.Entry{Action: "template.private.deleted", TargetKind: "template", TargetID: in.TID, TargetName: v.Title, WorkspaceID: ws.ID})
			return &struct{}{}, nil
		})
}

// privateScope loads a workspace, checks act and the flag, and returns its config chain.
func (s *Server) privateScope(ctx context.Context, p *auth.Principal, act authz.Action, id string) (*domain.Workspace, config.Chain, error) {
	ws, err := s.Authz.Workspace(ctx, p, act, id)
	if err != nil {
		return nil, nil, s.fail(err)
	}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: ws.ID}}
	if err := s.templatesOff(chain); err != nil {
		return nil, nil, err
	}
	return ws, chain, nil
}

func privateNotFound(tid string, err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return problem(http.StatusNotFound, "not_found", "Workspace template not found",
			"There is no template "+tid+" in this workspace: it was deleted, or it belongs to another workspace. The hub lists the ones you can use.")
	}
	return err
}

// privateSlug is a workspace template's id: a DNS label, never a bundled
// template's id (edge case: it gets a my- prefix), unique in the workspace.
func privateSlug(want string, taken map[string]bool) string {
	base := strings.Trim(domain.Slugify(want), "-")
	if base == "" {
		base = "template"
	}
	if len(base) > 55 {
		base = strings.TrimRight(base[:55], "-")
	}
	if c, err := bundledCatalog(); err == nil && c.Get(base) != nil {
		base = "my-" + base
	}
	slug := base
	for i := 2; taken[slug]; i++ {
		slug = fmt.Sprintf("%s-%d", base, i)
	}
	return slug
}
