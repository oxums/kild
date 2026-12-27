package api

// The warm pool of sandboxes (D359, core/sandbox/pool.go): what waits for the
// next ones, what that costs, and how many starts it served. Instance admins
// only, as it is about whole machines. Live: ephemeral sandbox.pool.changed
// events on the topic "nodes"; read the pool again then.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
)

// SandboxPoolSet changes the pool's settings; what is absent stays.
type SandboxPoolSet struct {
	Snapshots        *int   `json:"snapshots,omitempty" minimum:"0" doc:"sandbox.pool.snapshots: copies of each template that wait on disk. 0: no templates, every sandbox starts cold."`
	Running          *int   `json:"running,omitempty" minimum:"0" doc:"sandbox.pool.running: machines per template that run already."`
	MaxMemoryPercent *int   `json:"maxMemoryPercent,omitempty" minimum:"0" maximum:"100" doc:"sandbox.pool.max_memory: the most of a machine's memory those may take."`
	MaxBytes         *int64 `json:"maxBytes,omitempty" minimum:"0" doc:"sandbox.snapshot.max_bytes: the most disk space of a machine templates may take."`
}

// poolMemory is what a machine has free and in all ("" the server's).
func (s *Server) poolMemory(node string) (free, total uint64, ok bool) {
	if node == "" {
		h, err := deploy.ReadHostMemory()
		return h.AvailableBytes, h.TotalBytes, err == nil && h.TotalBytes > 0
	}
	places, _ := s.nodes.Places()
	for _, p := range places {
		if p.ID == node && p.Connected && p.MemoryFree >= 0 && p.MemoryTotal > 0 {
			return uint64(p.MemoryFree), uint64(p.MemoryTotal), true //nolint:gosec // not negative
		}
	}
	return 0, 0, false
}

// remoteDigest is an image's digest at its registry, "" when there is nobody to ask.
func (s *Server) remoteDigest(ctx context.Context, ref string) (string, error) {
	if s.cache.reg == nil {
		return "", nil
	}
	return s.cache.reg.RemoteDigest(ctx, ref) // the template's project is in ctx
}

func (s *Server) sandboxPoolChanged() {
	s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicNodes, Kind: "sandbox.pool.changed", SubjectID: "pool", Time: time.Now().UTC()})
}

func (s *Server) registerSandboxPool(m *sandbox.Manager) {
	tags := []string{"Sandboxes"}
	type poolOut struct{ Body *sandbox.Pool }
	show := func(ctx context.Context) (*poolOut, error) {
		p, err := m.Pool(ctx)
		if err != nil {
			return nil, s.fail(err)
		}
		return &poolOut{p}, nil
	}
	allowed := func(ctx context.Context) error {
		p, err := me(ctx)
		if err != nil {
			return err
		}
		return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-sandbox-pool", Method: http.MethodGet, Path: "/v1/sandboxes/pool", Tags: tags,
		Summary: "The warm pool of sandboxes", Description: "Templates sandboxes start from, how many copies and running machines wait, what they take, and how many starts they served. " +
			"A template is a machine that booted an image before and was saved before anything of anybody was in it; each environment has its own. Needs c/microvm. Instance admins only. " +
			"Live: sandbox.pool.changed on the topic nodes (ephemeral, without data)."},
		func(ctx context.Context, _ *empty) (*poolOut, error) {
			if err := allowed(ctx); err != nil {
				return nil, s.fail(err)
			}
			return show(ctx)
		})

	type poolSetIn struct{ Body SandboxPoolSet }
	huma.Register(s.api, huma.Operation{OperationID: "set-sandbox-pool", Method: http.MethodPut, Path: "/v1/sandboxes/pool", Tags: tags,
		Summary: "Size the warm pool", Description: "Writes the settings behind it (the same as PUT /v1/config/instance/sandbox.pool.snapshots and its neighbours) and applies them at once. What the body leaves out stays. Instance admins only."},
		func(ctx context.Context, in *poolSetIn) (*poolOut, error) {
			if err := allowed(ctx); err != nil {
				return nil, s.fail(err)
			}
			type change struct {
				key   string
				value json.RawMessage
			}
			var set []change
			add := func(key string, v any) { b, _ := json.Marshal(v); set = append(set, change{key, b}) }
			if v := in.Body.Snapshots; v != nil {
				add(sandbox.SetPoolSnapshots.Key, *v)
			}
			if v := in.Body.Running; v != nil {
				add(sandbox.SetPoolRunning.Key, *v)
			}
			if v := in.Body.MaxMemoryPercent; v != nil {
				add(sandbox.SetPoolMemory.Key, *v)
			}
			if v := in.Body.MaxBytes; v != nil {
				add(sandbox.SetSnapshotMaxBytes.Key, *v)
			}
			// All are checked before the first is written.
			for _, c := range set {
				_, _, def, err := s.settingTarget(ctx, config.ScopeInstance, c.key, "")
				if err != nil {
					return nil, s.fail(err)
				}
				if _, err := def.Normalize(c.value); err != nil {
					return nil, s.fail(fmt.Errorf("%w: %v", store.ErrInvalid, err))
				}
				if lock := s.cfg.Resolve(c.key, config.Instance).Locked; lock != "" {
					return nil, problem(http.StatusConflict, "setting_locked", "Set outside Kild", fmt.Sprintf("%s is set by %s; change it there.", c.key, lock))
				}
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, c := range set {
				ref := config.Ref{Scope: config.ScopeInstance}
				if err := s.cfg.Set(ref, c.key, c.value, p.User.ID); err != nil {
					return nil, s.fail(err)
				}
				s.publishSetting(ctx, ref, c.key)
			}
			m.PokePool()
			return show(ctx)
		})

	huma.Register(s.api, huma.Operation{OperationID: "delete-sandbox-template", Method: http.MethodDelete, Path: "/v1/sandboxes/pool/templates/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a sandbox template", Description: "Its files and the machines that wait on it go. Sandboxes that started from it go on, and the next cold start of its kind makes a new one. Instance admins only."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			if err := allowed(ctx); err != nil {
				return nil, s.fail(err)
			}
			t, err := m.DeleteTemplate(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "sandbox.template.delete", t.ID, t.Image, t.ProjectID, map[string]any{"environmentId": t.EnvironmentID, "kind": "sandbox_template"})
			return nil, nil
		})
}
