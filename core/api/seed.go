package api

import (
	"context"
	"encoding/json"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// SeedDemo creates the demo project of docs/ui/canvas.png (Redis with a
// volume, and a web app that references it) and deploys both on the fake
// pipeline. It does nothing when any project exists. For `kild dev`.
func (s *Server) SeedDemo(ctx context.Context) (bool, error) {
	list, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{Limit: 1})
	if err != nil || len(list.Items) > 0 {
		return false, err
	}
	ctx = store.WithActor(ctx, "system")
	redis, vol, webApp := domain.NewID(domain.PrefixResource), domain.NewID(domain.PrefixResource), domain.NewID(domain.PrefixResource)
	spec := func(v resourceSpec) json.RawMessage { return mustJSON(v) }
	doc := domain.NewDocument()
	doc.Resources[vol] = &domain.Resource{Kind: domain.KindVolume, Name: "redis-data",
		Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}, Spec: spec(resourceSpec{SizeBytes: 3 * gib})}
	doc.Resources[redis] = &domain.Resource{Kind: domain.KindDatabase, Name: "Redis",
		Icon:    domain.Icon{Kind: domain.IconSvgl, Value: "redis"},
		Volumes: []domain.VolumeAttachment{{Volume: vol, MountPath: "/data"}},
		Spec:    spec(resourceSpec{Source: &SourceView{Image: "redis:7.4-alpine"}, Config: defaultConfig(domain.KindDatabase)})}
	doc.Resources[webApp] = &domain.Resource{Kind: domain.KindService, Name: "Web app",
		Icon:      domain.Icon{Kind: domain.IconSvgl, Value: "safari"},
		Variables: map[string]domain.Variable{"REDIS_URL": {Value: "redis://${{ Redis.KILD_PRIVATE_DOMAIN }}:6379"}, "NODE_ENV": {Value: "production"}},
		Spec: spec(resourceSpec{Source: &SourceView{Repo: "github.com/example/web-app", Branch: "main"}, Config: defaultConfig(domain.KindService),
			URL: "https://example.com"})}

	var env *domain.Environment
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		ws := &domain.Workspace{Name: "Demo", Slug: "demo"}
		if err := tx.CreateWorkspace(ctx, ws, ""); err != nil {
			return err
		}
		p := &domain.Project{WorkspaceID: ws.ID, Name: "example-project", Description: "The demo app from the screenshots.",
			Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🚀"}}
		if err := tx.CreateProject(ctx, p); err != nil {
			return err
		}
		env = &domain.Environment{ProjectID: p.ID, Name: "production"}
		if err := tx.CreateEnvironment(ctx, env, nil); err != nil {
			return err
		}
		rev, err := tx.AppendRevision(ctx, env.ID, 1, doc, "Demo project")
		if err != nil {
			return err
		}
		if err := tx.SetPositions(ctx, p.ID, map[string]domain.Position{redis: {X: -420, Y: 40}, webApp: {X: 40, Y: -80}}); err != nil {
			return err
		}
		for _, id := range []string{redis, webApp} {
			if _, err := s.createDeployment(ctx, tx, env.ID, id, rev.Number, doc.Resources[id], deploymentMeta{Title: "Initial deploy"}, ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	s.index.put(env.ID, doc)
	return true, nil
}
