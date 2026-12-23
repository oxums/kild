package api

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

type CatalogKey struct {
	Name        string `json:"name"`
	Kind        string `json:"kind" enum:"user,export,platform,shared"`
	Description string `json:"description,omitempty"`
	Value       string `json:"value,omitempty" doc:"Raw, unresolved (may contain ${{ }}). Absent when sealed."`
	Sealed      bool   `json:"sealed"`
	Alias       string `json:"alias,omitempty" doc:"Railway name that resolves to the same value."`
}

type CatalogResource struct {
	ID       string              `json:"id"`
	Name     string              `json:"name"`
	Ref      string              `json:"ref" doc:"What to write before the dot in a reference: the name when it is a plain word, else the hostname."`
	Kind     domain.ResourceKind `json:"kind"`
	Icon     domain.Icon         `json:"icon"`
	Hostname string              `json:"hostname" doc:"Effective hostname."`
	Keys     []CatalogKey        `json:"keys" doc:"User variables (sorted), then exports, then platform values."`
}

type VariableCatalog struct {
	EnvironmentID string                 `json:"environmentId"`
	Resources     []CatalogResource      `json:"resources" doc:"Sorted by name."`
	Shared        []CatalogKey           `json:"shared"`
	Functions     []vars.CatalogFunction `json:"functions"`
}

var plainRef = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (s *Server) registerVarCatalog() {
	huma.Register(s.api, huma.Operation{OperationID: "variable-catalog", Method: http.MethodGet, Path: "/v1/environments/{id}/variables/catalog", Tags: []string{"Variables"},
		Summary: "Everything a variable value can reference",
		Description: "For editors' autocomplete: every resource's referenceable keys (user variables, exports, platform values) with descriptions and raw values, " +
			"the environment's shared variables, and the template functions. Sealed values are never returned. Uses your draft when you have one. " +
			"One read of the head (and draft) document. Cache it client-side and refetch on env events (changeset.updated, variables.changed, resource.*)."},
		func(ctx context.Context, in *idPath) (*struct{ Body VariableCatalog }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			doc := head.Document
			if cs, err := myDraft(ctx, s.st, p, e.ID); err == nil && cs != nil {
				if draft, _, err := s.st.DraftDocument(ctx, cs.ID); err == nil {
					doc = draft
				}
			}
			return &struct{ Body VariableCatalog }{variableCatalog(pr, e, doc, s.version)}, nil
		})
}

func variableCatalog(pr *domain.Project, e *domain.Environment, doc *domain.Document, version string) VariableCatalog {
	hosts := domain.EffectiveHostnames(doc)
	out := VariableCatalog{EnvironmentID: e.ID, Resources: []CatalogResource{}, Shared: []CatalogKey{}, Functions: vars.Functions}
	for id, r := range doc.Resources {
		if r == nil || r.InHA() && !r.InHA(domain.HADatabase, domain.HAReader) { // D360: those two have the addresses
			continue
		}
		cr := CatalogResource{ID: id, Name: r.Name, Ref: r.Name, Kind: r.Kind, Icon: r.Icon, Hostname: hosts[id], Keys: []CatalogKey{}}
		if !plainRef.MatchString(r.Name) {
			cr.Ref = cr.Hostname
		}
		if cr.Icon.Kind == "" {
			cr.Icon = defaultIcon
		}
		for _, k := range sortedKeys(r.Variables) {
			cr.Keys = append(cr.Keys, catalogKey(k, "user", r.Variables[k]))
		}
		ex := vars.Exports(r)
		for _, k := range sortedKeys(ex) {
			cr.Keys = append(cr.Keys, CatalogKey{Name: k, Kind: "export", Description: ex[k].Description, Value: ex[k].Template})
		}
		for _, pv := range vars.PlatformVars(vars.Platform{Project: pr, Env: e, ResourceID: id, Resource: r, Host: hosts[id], Version: version}) {
			ck := CatalogKey{Name: pv.Name, Kind: "platform", Description: pv.Description, Value: pv.Value, Alias: pv.Alias}
			if pv.Secret {
				ck.Value, ck.Sealed = "", true
			}
			cr.Keys = append(cr.Keys, ck)
		}
		out.Resources = append(out.Resources, cr)
	}
	sort.Slice(out.Resources, func(i, j int) bool {
		return strings.ToLower(out.Resources[i].Name) < strings.ToLower(out.Resources[j].Name)
	})
	for _, k := range sortedKeys(doc.SharedVariables) {
		out.Shared = append(out.Shared, catalogKey(k, "shared", doc.SharedVariables[k]))
	}
	return out
}

func catalogKey(name, kind string, v domain.Variable) CatalogKey {
	k := CatalogKey{Name: name, Kind: kind, Sealed: vars.IsSealed(v)}
	if !k.Sealed {
		k.Value = v.Value
	}
	return k
}
