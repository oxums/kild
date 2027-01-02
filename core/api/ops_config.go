package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/inspector"
	"github.com/lu2000luk/kild/core/store"
)

type ChainQuery struct {
	WorkspaceID   string `query:"workspaceId" doc:"Include this workspace's overrides."`
	ProjectID     string `query:"projectId" doc:"Include this project's overrides."`
	EnvironmentID string `query:"environmentId" doc:"Include this environment's overrides."`
}

// chain is the caller's resolution chain: instance, the scopes asked for (that they may read), and themselves.
func (s *Server) chain(ctx context.Context, p *auth.Principal, q ChainQuery) (config.Chain, error) {
	c := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeUser, ID: p.User.ID}}
	for _, ref := range []config.Ref{{Scope: config.ScopeWorkspace, ID: q.WorkspaceID}, {Scope: config.ScopeProject, ID: q.ProjectID}, {Scope: config.ScopeEnvironment, ID: q.EnvironmentID}} {
		if ref.ID == "" {
			continue
		}
		r, err := s.Authz.Scope(ctx, ref)
		if err != nil {
			return nil, err
		}
		if err := s.Authz.Check(ctx, p, authz.Read, r); err != nil {
			return nil, err
		}
		c = append(c, ref)
	}
	return c, nil
}

func (s *Server) registerConfig() {
	tags := []string{"Settings"}

	type listIn struct {
		ChainQuery
		Client bool `query:"client" doc:"Only settings the dashboard uses. Always true for non-admins."`
	}
	type listOut struct {
		Body struct {
			Defs   []*config.Def     `json:"defs"`
			Values []config.Resolved `json:"values"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-settings", Method: http.MethodGet, Path: "/v1/config", Tags: tags,
		Summary: "Settings and their values for you", Description: "Each value says where it came from (default, file, env, or an override at a scope). Resolved in one store query for the whole chain."},
		func(ctx context.Context, in *listIn) (*listOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := s.chain(ctx, p, in.ChainQuery)
			if err != nil {
				return nil, s.fail(err)
			}
			clientOnly := in.Client || !authz.Admin(p, authz.Read)
			out := &listOut{}
			out.Body.Defs, out.Body.Values = config.Defs(clientOnly), s.cfg.ResolveAll(c, clientOnly)
			return out, nil
		})

	type schemaIn struct {
		Client bool `query:"client"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "settings-schema", Method: http.MethodGet, Path: "/v1/config/schema", Tags: tags,
		Summary: "Every setting's definition", Description: "Type, default, range, unit, allowed scopes. Non-admins get the dashboard's settings only."},
		func(ctx context.Context, in *schemaIn) (*struct{ Body []*config.Def }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []*config.Def }{config.Defs(in.Client || !authz.Admin(p, authz.Read))}, nil
		})

	type setIn struct {
		Scope config.Scope `path:"scope" enum:"instance,workspace,project,environment,user"`
		Key   string       `path:"key"`
		ID    string       `query:"id" doc:"The scope's id (workspace, project or environment). Not used for instance; defaults to you for user."`
		Body  struct {
			Value   json.RawMessage `json:"value"`
			Confirm bool            `json:"confirm,omitempty" doc:"Required for settings marked dangerous, and for a number of things to keep that deletes some of what is kept now, and for a cluster.listen that keeps nodes from coming back: the answer says what (428)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-setting", Method: http.MethodPut, Path: "/v1/config/{scope}/{key}", Tags: tags,
		Summary: "Override a setting at a scope", Description: "Validated against the setting's definition. Returns the value now in effect at that scope. Changes are published on config.<scope>[.<id>]."},
		func(ctx context.Context, in *setIn) (*struct{ Body config.Resolved }, error) {
			p, ref, def, err := s.settingTarget(ctx, in.Scope, in.Key, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if def.Dangerous && !in.Body.Confirm {
				return nil, confirmRequired(fmt.Sprintf("Changing %s (%s)", def.Title, def.Key), `"confirm": true`)
			}
			if _, err := def.Normalize(in.Body.Value); err != nil {
				return nil, s.fail(fmt.Errorf("%w: %v", store.ErrInvalid, err))
			}
			if lock := s.cfg.Resolve(in.Key, config.Instance).Locked; ref.Scope == config.ScopeInstance && lock != "" {
				return nil, problem(http.StatusConflict, "setting_locked", "Set outside Kild", fmt.Sprintf("%s is set by %s; change it there.", in.Key, lock))
			}
			if err := s.checkBuildList(ctx, ref, in.Key, in.Body.Value); err != nil {
				return nil, s.fail(err)
			}
			if !in.Body.Confirm {
				ls, err := s.settingDeletes(ctx, ref, in.Key, in.Body.Value)
				if err := s.askDeletes(ctx, ls, err, `"confirm": true`); err != nil {
					return nil, err
				}
				if err := s.askCuts(ctx, ref, in.Key, in.Body.Value, `"confirm": true`); err != nil {
					return nil, s.fail(err)
				}
			}
			if err := s.changeSetting(ctx, ref, in.Key, in.Body.Value, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			return s.settingSaved(ctx, ref, in.Key, "setting.changed"), nil
		})

	type resetIn struct {
		Scope   config.Scope `path:"scope" enum:"instance,workspace,project,environment,user"`
		Key     string       `path:"key"`
		ID      string       `query:"id"`
		Confirm bool         `query:"confirm" doc:"Required when the value that applies then keeps less, and so deletes some of what is kept now, or keeps nodes from coming back: the answer says what (428)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "reset-setting", Method: http.MethodDelete, Path: "/v1/config/{scope}/{key}", Tags: tags,
		Summary: "Remove an override", Description: "Returns the value now in effect (inherited from the next layer)."},
		func(ctx context.Context, in *resetIn) (*struct{ Body config.Resolved }, error) {
			p, ref, _, err := s.settingTarget(ctx, in.Scope, in.Key, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				ls, err := s.settingDeletes(ctx, ref, in.Key, nil)
				if err := s.askDeletes(ctx, ls, err, "?confirm=true"); err != nil {
					return nil, err
				}
				if err := s.askCuts(ctx, ref, in.Key, nil, "?confirm=true"); err != nil {
					return nil, s.fail(err)
				}
			}
			if err := s.changeSetting(ctx, ref, in.Key, nil, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			return s.settingSaved(ctx, ref, in.Key, "setting.reset"), nil
		})
}

// lastingSettings are what people set for themselves and what goes on working when their session is over: SSH keys
// are a way in, and the assistant follows its notes in every conversation from then on.
var lastingSettings = []string{setSSHKeys.Key, assistant.SetPersonalMemory.Key, assistant.SetProjectMemory.Key}

// settingSaved publishes a change and answers with the value in effect, and what it means for services that run now.
// The audit log gets who did it, but not the value, which may be a secret, and not how people like their own pages.
func (s *Server) settingSaved(ctx context.Context, ref config.Ref, key, action string) *struct{ Body config.Resolved } {
	if ref.Scope != config.ScopeUser || slices.Contains(lastingSettings, key) {
		e := audit.Entry{Action: action, TargetKind: "setting", TargetID: key, TargetName: key, Meta: map[string]any{"scope": ref.Scope, "id": ref.ID}}
		switch ref.Scope {
		case config.ScopeWorkspace:
			e.WorkspaceID = ref.ID
		case config.ScopeProject:
			e.ProjectID = ref.ID
		}
		s.auditQuiet(ctx, e)
	}
	out := &struct{ Body config.Resolved }{s.publishSetting(ctx, ref, key)}
	if kind, ok := strings.CutPrefix(key, "deploy.instance."); ok {
		out.Body.Warning = s.movesNext(ctx, kind, ref)
	}
	return out
}

// changeSetting saves a value, or for nil takes the override away. Stored
// requests over a lower number go at once: that was agreed to, and nothing else
// deletes them (inspector.Less).
func (s *Server) changeSetting(ctx context.Context, ref config.Ref, key string, value any, by string) error {
	var was *config.Resolver
	if key == inspector.SetKeepCount.Key && s.insp != nil {
		v := s.cfg.Resolve(key, config.Chain{ref})
		var old any // nil: there was no override
		if v.Source == config.FromOverride && v.Ref != nil && *v.Ref == ref {
			old = v.Value
		}
		var err error
		if was, err = s.cfg.With(ref, key, old); err != nil {
			return err
		}
	}
	var err error
	if value == nil {
		err = s.cfg.Reset(ref, key)
	} else {
		err = s.cfg.Set(ref, key, value, by)
	}
	if err != nil || was == nil {
		return err
	}
	if _, err := s.insp.Less(ctx, s.cfg, was, true); err != nil {
		s.log.Warn("stored requests over the new number stay until they reach their age", "err", err)
	}
	return nil
}

// settingTarget checks that the caller may override key at scope.
func (s *Server) settingTarget(ctx context.Context, scope config.Scope, key, id string) (*auth.Principal, config.Ref, *config.Def, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, config.Ref{}, nil, err
	}
	def, ok := config.Lookup(key)
	if !ok {
		return nil, config.Ref{}, nil, fmt.Errorf("setting %q: %w", key, store.ErrNotFound)
	}
	ref := config.Ref{Scope: scope, ID: id}
	switch scope {
	case config.ScopeInstance:
		ref.ID = ""
	case config.ScopeUser:
		if ref.ID == "" {
			ref.ID = p.User.ID
		}
	default:
		if ref.ID == "" {
			return nil, ref, nil, fmt.Errorf("%w: ?id= names the %s", store.ErrInvalid, scope)
		}
	}
	if !def.Allows(scope) {
		return nil, ref, nil, fmt.Errorf("%w: %s cannot be set per %s", store.ErrInvalid, key, scope)
	}
	if !def.Client && !p.IsAdmin() {
		return nil, ref, nil, authz.ErrForbidden
	}
	r, err := s.Authz.Scope(ctx, ref)
	if err != nil {
		return nil, ref, nil, err
	}
	if err := s.Authz.Check(ctx, p, authz.Manage, r); err != nil {
		return nil, ref, nil, err
	}
	// What only admins set can decide who gets in or what runs for others.
	if scope == config.ScopeInstance || !def.Client || slices.Contains(lastingSettings, key) {
		if err := s.Auth.Lasting(p); err != nil {
			return nil, ref, nil, err
		}
	}
	return p, ref, def, nil
}

// publishSetting emits config.changed with the value now in effect at ref.
func (s *Server) publishSetting(ctx context.Context, ref config.Ref, key string) config.Resolved {
	chain := config.Chain{{Scope: config.ScopeInstance}}
	if ref.Scope != config.ScopeInstance {
		chain = append(chain, ref)
	}
	res := s.cfg.Resolve(key, chain)
	if err := s.bus.Publish(ctx, store.NewEvent(ctx, domain.TopicConfig(string(ref.Scope), ref.ID), "config.changed", key, res)); err != nil {
		s.log.Warn("publish config.changed", "err", err)
	}
	return res
}
