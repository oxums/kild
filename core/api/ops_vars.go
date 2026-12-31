package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
)

// Variables (docs/11 "Variables"): staging helpers for sealed and shared
// variables, the resolved preview, suggested variables, and the activity feed.

// SharedVariableInput sets one shared variable of an environment.
type SharedVariableInput struct {
	Value  string `json:"value" doc:"The value; may reference other variables with ${{ … }}."`
	Sealed bool   `json:"sealed,omitempty" doc:"Write-only: encrypted at rest and never returned."`
	Scope  string `json:"scope,omitempty" enum:"build,run,both" doc:"When it is available (default both)."`
}

// platform is the input of a resource's platform values for views (no deployment yet).
func (s *Server) platform(pr *domain.Project, e *domain.Environment, doc *domain.Document, id string) vars.Platform {
	return vars.Platform{Project: pr, Env: e, ResourceID: id, Resource: doc.Resources[id], Host: domain.EffectiveHostnames(doc)[id],
		Version: s.version, DefaultPort: deploy.DefaultPort(s.cfg, e.ProjectID, e.ID),
		TCPHost: config.UIDomainsTCPHost.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}, {Scope: config.ScopeEnvironment, ID: e.ID}}), PublicHost: config.PublicHost(s.cfg),
		Via: func(server string) string { return s.routers.Carrier(server).Address }}
}

// prepareVariables checks variable names, generates template functions and
// encrypts sealed values of a staged resource edit, in place.
func (s *Server) prepareVariables(ctx context.Context, tx store.Tx, e *domain.Environment, resID string, rp *ResourcePatch) error {
	for k, v := range rp.Variables {
		if err := vars.ValidateName(k); err != nil {
			return err
		}
		if v != nil {
			out, err := vars.ExpandFunctions(*v)
			if err != nil {
				return err
			}
			rp.Variables[k] = &out
		}
	}
	for k, v := range rp.SealedVariables {
		if err := vars.ValidateName(k); err != nil {
			return err
		}
		if _, both := rp.Variables[k]; both {
			return fmt.Errorf("%w: %s is in both variables and sealedVariables; send it in one of them", store.ErrInvalid, k)
		}
		if v != nil {
			sealed, err := vars.Seal(ctx, s.st.Sealer(), tx, e.ProjectID, e.ID, resID, k, *v)
			if err != nil {
				return err
			}
			rp.SealedVariables[k] = &sealed
		}
	}
	return nil
}

// sharedPatch builds the document-level patch that sets shared variables.
func (s *Server) sharedPatch(ctx context.Context, tx store.Tx, e *domain.Environment, draft *domain.Document, in map[string]*SharedVariableInput) (domain.Patch, error) {
	if len(in) == 0 {
		return domain.Patch{}, fmt.Errorf("%w: shared needs at least one variable", store.ErrInvalid)
	}
	edits := map[string]any{}
	check := draft.Clone()
	if check.SharedVariables == nil {
		check.SharedVariables = map[string]domain.Variable{}
	}
	for k, v := range in {
		if err := vars.ValidateName(k); err != nil {
			return domain.Patch{}, err
		}
		if v == nil {
			edits[k] = nil
			delete(check.SharedVariables, k)
			continue
		}
		scope := domain.VariableScope(v.Scope)
		if scope == "both" {
			scope = domain.VarBoth
		}
		var val string
		var err error
		if v.Sealed {
			val, err = vars.Seal(ctx, s.st.Sealer(), tx, e.ProjectID, e.ID, vars.SharedOwner, k, v.Value)
		} else {
			val, err = vars.ExpandFunctions(v.Value)
		}
		if err != nil {
			return domain.Patch{}, err
		}
		nv := domain.Variable{Value: val, Sealed: v.Sealed, Scope: scope, Rotation: check.SharedVariables[k].Rotation} // a new value keeps its schedule
		edits[k] = nv
		check.SharedVariables[k] = nv
	}
	if path := vars.Cycle(check); path != nil {
		return domain.Patch{}, fmt.Errorf("%w: variable references form a cycle: %s", store.ErrInvalid, strings.Join(path, " → "))
	}
	return domain.Patch{Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"sharedVariables": edits})}, nil
}

// ResolvedVariable is one value a deployment would get now.
type ResolvedVariable struct {
	Name   string `json:"name"`
	Value  string `json:"value,omitempty" doc:"Absent when secret."`
	Secret bool   `json:"secret,omitempty" doc:"Sealed, or built from a sealed value: masked."`
	Build  bool   `json:"build" doc:"Available at build time."`
	Run    bool   `json:"run" doc:"Available at run time."`
}

// ResolvedVariables is the resolved preview.
type ResolvedVariables struct {
	Variables []ResolvedVariable `json:"variables"`
	Warnings  []string           `json:"warnings" doc:"References that match nothing, and similar problems a deploy would log."`
}

func (s *Server) registerVariables() {
	tags := []string{"Variables"}
	huma.Register(s.api, huma.Operation{OperationID: "resolve-resource-variables", Method: http.MethodGet, Path: "/v1/resources/{id}/variables/resolved", Tags: tags,
		Summary: "What a deployment of this resource would get now",
		Description: "Every reference expanded, the attached shared variables and the platform values, as frozen when a deployment is created. " +
			"Sealed values, and values built from them, are masked. Uses your draft when you have one. A reference cycle answers 422 with the cycle."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body ResolvedVariables }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, head, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			doc := head.Document
			if cs, err := myDraft(ctx, s.st, p, e.ID); err == nil && cs != nil {
				if draft, _, err := s.st.DraftDocument(ctx, cs.ID); err == nil && draft.Resources[in.ID] != nil {
					doc = draft
				}
			}
			platform := func(id string) map[string]string {
				if doc.Resources[id] == nil {
					return nil
				}
				out := map[string]string{}
				for _, v := range vars.PlatformVars(s.platform(pr, e, doc, id)) {
					out[v.Name] = v.Value
				}
				return out
			}
			masked := func(context.Context, string, string, string) (string, error) { return "", nil } // never decrypt for a preview
			res, err := vars.Resolve(ctx, vars.Input{Doc: doc, ResourceID: in.ID, Platform: platform, Open: masked,
				RailwayAliases: deploy.RailwayAliases(s.cfg, pr.ID)})
			if err != nil {
				return nil, s.fail(err)
			}
			out := ResolvedVariables{Variables: []ResolvedVariable{}, Warnings: res.Warnings}
			if out.Warnings == nil {
				out.Warnings = []string{}
			}
			names := map[string]bool{}
			for k := range res.Build {
				names[k] = true
			}
			for k := range res.Run {
				names[k] = true
			}
			for _, k := range sortedKeys(names) {
				_, b := res.Build[k]
				rv, r := res.Run[k]
				if !r {
					rv = res.Build[k]
				}
				x := ResolvedVariable{Name: k, Secret: res.Secret[k], Build: b, Run: r}
				if !x.Secret {
					x.Value = rv
				}
				out.Variables = append(out.Variables, x)
			}
			return &struct{ Body ResolvedVariables }{out}, nil
		})

	type suggestIn struct {
		ID   string `path:"id"`
		Body struct {
			Files map[string]string `json:"files" doc:"Repository files, path → content: .env.example, .env.sample, .env.*, docker-compose.yml. A bare .env is ignored (it holds real secrets)." maxProperties:"200"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "suggest-resource-variables", Method: http.MethodPost, Path: "/v1/resources/{id}/variables/suggest", Tags: tags,
		Summary: "Variables the repository's files name that the resource does not set yet",
		Description: "Reads dotenv example files and Compose environment sections. Names that look secret are flagged to import as sealed. " +
			"Nothing is stored: stage the ones you want with POST /v1/environments/{id}/changeset/changes."},
		func(ctx context.Context, in *suggestIn) (*struct{ Body []vars.Suggestion }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, _, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := vars.Suggest(r, in.Body.Files)
			if out == nil {
				out = []vars.Suggestion{}
			}
			return &struct{ Body []vars.Suggestion }{out}, nil
		})
}

func (s *Server) registerActivity() {
	type activityIn struct {
		ID            string `path:"id" doc:"Project id."`
		EnvironmentID string `query:"environmentId" doc:"Only this environment's entries."`
		Before        uint64 `query:"before" doc:"Only entries older than this seq (the last seq of the previous page)."`
		Limit         int    `query:"limit" minimum:"0" maximum:"500" default:"50"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-project-activity", Method: http.MethodGet, Path: "/v1/projects/{id}/activity", Tags: []string{"Activity"},
		Summary: "Who did what in a project, newest first",
		Description: "Applied changes, deployments started, live, failed, crashed, cancelled, restarts and cron runs. " +
			"Live entries arrive as \"activity\" events on the project.<id> topic (WebSocket /v1/live or /v1/live/stream)."},
		func(ctx context.Context, in *activityIn) (*struct{ Body []activity.Item }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			items, err := activity.List(ctx, s.st, in.ID, in.EnvironmentID, in.Before, in.Limit)
			if err != nil {
				return nil, s.fail(err)
			}
			sort.SliceStable(items, func(i, j int) bool { return items[i].Seq > items[j].Seq })
			return &struct{ Body []activity.Item }{items}, nil
		})
}
