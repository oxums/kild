package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/quota"
)

func TestDBQuotaFull(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	s := &Server{cfg: cfg}
	s.team.quota = quota.New(cfg)
	pr := &domain.Project{ID: "p1", WorkspaceID: "w1"}
	s.data.sizes = map[string]dbSize{"a": {Project: "p1", Workspace: "w1", Bytes: 2 << 20}}
	ctx := context.Background()
	if err := s.dbQuotaFull(ctx, pr, "A write to db"); err != nil {
		t.Fatalf("no quota set: %v", err)
	}
	if err := cfg.Set(config.Ref{Scope: config.ScopeProject, ID: "p1"}, "quota.project.database_bytes", float64(2<<20), "test"); err != nil {
		t.Fatal(err)
	}
	err := s.dbQuotaFull(ctx, pr, "A write to db")
	if err == nil || !strings.Contains(err.Error(), "quota.project.database_bytes") || !strings.Contains(err.Error(), "2.0 MiB") {
		t.Fatalf("at the limit: %v", err)
	}
	s.data.sizes["a"] = dbSize{Project: "p1", Workspace: "w1", Bytes: 1 << 20}
	if err := s.dbQuotaFull(ctx, pr, "A write to db"); err != nil {
		t.Fatalf("under the limit: %v", err)
	}
}
