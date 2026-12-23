package api

// Platform feature flags (D100, core/flags): the flag list comes from the code
// declarations (flags.Define / flags.Adopt); values are config overrides at
// instance or project scope, so they follow the settings rules (who may set
// what, env/file locks, config.changed live events).

import (
	"context"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
)

// Surfaces gated by a config entry since P3 wave 1, listed as flags without touching their code.
var _ = flags.Adopt(sandbox.SetEnabled, flags.Beta) // the Sandboxes tab and API (D90)

// FlagView is one flag with its values.
type FlagView struct {
	Key         string        `json:"key" doc:"Config key, e.g. flags.assistant or sandbox.enabled."`
	Title       string        `json:"title"`
	Description string        `json:"description,omitempty"`
	Stage       flags.Stage   `json:"stage" enum:"experimental,beta,stable"`
	Default     bool          `json:"default"`
	PerProject  bool          `json:"perProject" doc:"A project may override the instance value."`
	Instance    bool          `json:"instance" doc:"Value for the whole instance."`
	Locked      string        `json:"locked,omitempty" doc:"Env var or file that fixes the instance value."`
	Project     *bool         `json:"project,omitempty" doc:"The project's own override, when it has one."`
	Enabled     bool          `json:"enabled" doc:"What applies: the project's value when asked for one, else the instance's."`
	Source      config.Source `json:"source" doc:"Where Enabled comes from."`
}

func flagView(cfg *config.Resolver, f *flags.Flag, projectID string) FlagView {
	d := f.Def()
	inst := cfg.Resolve(f.Key, config.Instance)
	v := FlagView{Key: f.Key, Title: d.Title, Description: d.Description, Stage: f.Stage, Default: d.Default == true,
		PerProject: f.PerProject(), Instance: inst.Value == true, Locked: inst.Locked, Enabled: inst.Value == true, Source: inst.Source}
	if projectID != "" && v.PerProject {
		r := cfg.Resolve(f.Key, flags.Chain(projectID))
		v.Enabled, v.Source = r.Value == true, r.Source
		if r.Ref != nil && r.Ref.Scope == config.ScopeProject {
			on := r.Value == true
			v.Project = &on
		}
	}
	return v
}

func (s *Server) registerFlags() {
	tags := []string{"Feature flags"}
	type listIn struct {
		ProjectID string `query:"projectId" doc:"Also show this project's overrides and effective values."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-flags", Method: http.MethodGet, Path: "/v1/flags", Tags: tags,
		Summary: "Platform feature flags", Description: "Every flag declared in code, with its stage, instance value and (with projectId) the project's override and effective value. Non-admins see the flags the dashboard uses."},
		func(ctx context.Context, in *listIn) (*struct {
			Body struct {
				Items []FlagView `json:"items"`
			}
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.ProjectID != "" {
				if _, err := s.chain(ctx, p, ChainQuery{ProjectID: in.ProjectID}); err != nil {
					return nil, s.fail(err)
				}
			}
			out := &struct {
				Body struct {
					Items []FlagView `json:"items"`
				}
			}{}
			out.Body.Items = []FlagView{}
			for _, f := range flags.All() {
				if f.Def().Client || authz.Admin(p, authz.Read) {
					out.Body.Items = append(out.Body.Items, flagView(s.cfg, f, in.ProjectID))
				}
			}
			return out, nil
		})

	type setIn struct {
		Key  string `path:"key"`
		Body struct {
			Enabled   bool   `json:"enabled"`
			ProjectID string `json:"projectId,omitempty" doc:"Set it for this project only. Empty: the whole instance (admins)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-flag", Method: http.MethodPut, Path: "/v1/flags/{key}", Tags: tags,
		Summary: "Turn a flag on or off", Description: "For the instance (admins) or one project (its managers, for flags a project may override). Audited; published as config.changed."},
		func(ctx context.Context, in *setIn) (*struct{ Body FlagView }, error) {
			f, ref, err := s.flagTarget(ctx, in.Key, in.Body.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			if lock := s.cfg.Resolve(f.Key, config.Instance).Locked; ref.Scope == config.ScopeInstance && lock != "" {
				return nil, problem(http.StatusConflict, "setting_locked", "Set outside Kild", fmt.Sprintf("%s is set by %s; change it there.", f.Key, lock))
			}
			before := flagView(s.cfg, f, in.Body.ProjectID)
			p, _ := me(ctx)
			if err := s.cfg.Set(ref, f.Key, in.Body.Enabled, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			s.publishSetting(ctx, ref, f.Key)
			after := flagView(s.cfg, f, in.Body.ProjectID)
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "flag.set", TargetKind: "flag", TargetID: f.Key, TargetName: after.Title,
				ProjectID: in.Body.ProjectID, Before: before.Enabled, After: after.Enabled})
			return &struct{ Body FlagView }{after}, nil
		})

	type resetIn struct {
		Key       string `path:"key"`
		ProjectID string `query:"projectId" doc:"Remove this project's override. Empty: the instance override (admins)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "reset-flag", Method: http.MethodDelete, Path: "/v1/flags/{key}", Tags: tags,
		Summary: "Remove a flag override", Description: "The project (or instance) inherits again from the next layer. Answers the value now in effect."},
		func(ctx context.Context, in *resetIn) (*struct{ Body FlagView }, error) {
			f, ref, err := s.flagTarget(ctx, in.Key, in.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.cfg.Reset(ref, f.Key); err != nil {
				return nil, s.fail(err)
			}
			s.publishSetting(ctx, ref, f.Key)
			v := flagView(s.cfg, f, in.ProjectID)
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "flag.reset", TargetKind: "flag", TargetID: f.Key, TargetName: v.Title, ProjectID: in.ProjectID, After: v.Enabled})
			return &struct{ Body FlagView }{v}, nil
		})
}

// flagTarget finds the flag and checks the caller may set it at the scope.
func (s *Server) flagTarget(ctx context.Context, key, projectID string) (*flags.Flag, config.Ref, error) {
	f, ok := flags.Lookup(key)
	if !ok {
		return nil, config.Ref{}, fmt.Errorf("flag %q: %w (GET /v1/flags lists them)", key, store.ErrNotFound)
	}
	scope := config.ScopeInstance
	if projectID != "" {
		if !f.PerProject() {
			return nil, config.Ref{}, fmt.Errorf("%w: %s applies to the whole instance; set it without a project", store.ErrInvalid, f.Key)
		}
		scope = config.ScopeProject
	}
	_, ref, _, err := s.settingTarget(ctx, scope, f.Key, projectID)
	if err == nil && scope == config.ScopeInstance {
		p, _ := me(ctx)
		if !p.IsAdmin() {
			err = authz.ErrForbidden
		}
	}
	return f, ref, err
}
