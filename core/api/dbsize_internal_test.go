package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/quota"
)

func TestDBUsageAndLevel(t *testing.T) {
	sizes := map[string]dbSize{
		"a": {Project: "p1", Workspace: "w1", Bytes: 600},
		"b": {Project: "p1", Workspace: "w1", Bytes: 300},
		"c": {Project: "p2", Workspace: "w1", Bytes: 100},
		"d": {Project: "p3", Workspace: "", Bytes: 50},
	}
	if prj, ws := dbUsage(sizes, "p1", "w1"); prj != 900 || ws != 1000 {
		t.Fatalf("p1: %v %v", prj, ws)
	}
	if prj, ws := dbUsage(sizes, "p3", ""); prj != 50 || ws != 0 {
		t.Fatalf("p3 without a workspace: %v %v", prj, ws)
	}
	for _, c := range []struct {
		used, limit float64
		warn        int
		want        string
	}{
		{900, 0, 80, "ok"}, // no limit
		{799, 1000, 80, "ok"},
		{800, 1000, 80, "warn"},
		{1000, 1000, 80, "full"},
		{1200, 1000, 80, "full"},
		{500, 1000, 50, "warn"},
	} {
		if got := dbLevel(c.used, c.limit, c.warn); got != c.want {
			t.Errorf("dbLevel(%v, %v, %d) = %s, want %s", c.used, c.limit, c.warn, got, c.want)
		}
	}
}

func TestFreesSpace(t *testing.T) {
	for _, c := range []struct {
		engine, q string
		want      bool
	}{
		{"postgres", "DELETE FROM items WHERE id = 1", true},
		{"postgres", "  drop table items;", true},
		{"mysql", "TRUNCATE items", true},
		{"postgres", "INSERT INTO items VALUES (1)", false},
		{"postgres", "UPDATE items SET a = 1", false},
		{"postgres", "deleted_at", false},
		{"redis", "DEL key1 key2", true},
		{"redis", "flushdb", true},
		{"redis", "SET k v", false},
		{"mongo", `{"delete": "items", "deletes": [{"q": {}, "limit": 0}]}`, true},
		{"mongo", `{ "drop": "items" }`, true},
		{"mongo", `{"insert": "items", "documents": [{"drop": 1}]}`, false},
		{"mongo", `not json`, false},
	} {
		if got := freesSpace(c.engine, c.q); got != c.want {
			t.Errorf("freesSpace(%s, %q) = %v, want %v", c.engine, c.q, got, c.want)
		}
	}
}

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
