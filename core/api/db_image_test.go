package api_test

import (
	"slices"
	"testing"
)

// A database's image switch (D113): same engine stages the image, a risky
// switch needs the name, freshVolume leaves the old volume detached, another
// product brings its variables; a type change replaces the database in place.
func TestDatabaseImageAndType(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("dbs")
	envID := p.Environment.ID
	env := "/v1/environments/" + envID
	web, _ := owner.stageService(envID, "web")

	var st stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"templateId": "postgres", "values": map[string]string{"VERSION": "16"}, "connectTo": web}, &st)
	pg := st.IDs["postgres"]
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{
		"variables": map[string]string{"PG_HOST": "${{ Postgres.PGHOST }}"},
		"dependsOn": []map[string]string{{"service": pg, "condition": "healthy"}}}}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	base := "/v1/resources/" + pg + "/database"

	var imgs struct {
		Repo, Major, TemplateID string
		Images                  []struct{ Image, Repo, Risk string }
		Types                   []struct {
			TemplateID string
			Breaks     []struct{ Variable, Key string }
		}
		References []struct{ Resource, Variable, Key string }
		Volumes    []string
	}
	owner.ok("GET", base+"/images", nil, &imgs)
	if imgs.Repo != "postgres" || imgs.Major != "16" || imgs.TemplateID != "postgres" || len(imgs.Volumes) != 1 {
		t.Fatalf("images: %+v", imgs)
	}
	if !slices.ContainsFunc(imgs.Images, func(c struct{ Image, Repo, Risk string }) bool {
		return c.Image == "pgvector/pgvector:pg16" && c.Risk == "none"
	}) {
		t.Errorf("no pgvector:pg16 choice: %+v", imgs.Images)
	}
	if len(imgs.References) != 2 {
		t.Errorf("references: %+v", imgs.References)
	}

	// Same major: staged at once.
	var sw struct {
		Risk     string
		Detached []string
	}
	owner.ok("POST", base+"/image", map[string]any{"image": "pgvector/pgvector:pg16"}, &sw)
	if sw.Risk != "none" {
		t.Errorf("switch: %+v", sw)
	}
	// Another major: 428 until confirmed; freshVolume keeps the old volume detached.
	owner.fails(428, "confirmation_required", "POST", base+"/image", map[string]any{"image": "postgres:17"})
	owner.fails(422, "engine_mismatch", "POST", base+"/image", map[string]any{"image": "mysql:8.4", "confirm": "Postgres"})
	owner.ok("POST", base+"/image", map[string]any{"image": "postgres:17", "freshVolume": true, "confirm": "Postgres"}, &sw)
	if sw.Risk != "major" || len(sw.Detached) != 1 {
		t.Errorf("major switch: %+v", sw)
	}
	if len(sw.Detached) == 1 && sw.Detached[0] != "postgres-data" {
		t.Errorf("detached %v, want postgres-data", sw.Detached)
	}
	owner.ok("GET", base+"/images", nil, &imgs)
	if len(imgs.Volumes) != 1 || imgs.Volumes[0] != "postgres-data-2" {
		t.Errorf("mounts %v after a fresh start, want the new postgres-data-2", imgs.Volumes)
	}

	// Type change: refused without the name, then a MySQL takes its name; web waits for it.
	owner.fails(428, "confirmation_required", "POST", base+"/replace", map[string]any{"templateId": "mysql"})
	owner.fails(422, "same_engine", "POST", base+"/replace", map[string]any{"templateId": "postgres", "confirm": "Postgres"})
	var rep struct {
		ResourceID string
		Detached   []string
		Breaks     []struct{ Variable, Key string }
		Notes      []string
	}
	owner.ok("POST", base+"/replace", map[string]any{"templateId": "mysql", "confirm": "Postgres"}, &rep)
	if rep.ResourceID == "" || rep.ResourceID == pg || len(rep.Breaks) != 1 || rep.Breaks[0].Key != "PGHOST" {
		t.Fatalf("replace: %+v", rep)
	}
	var after struct {
		Resources []struct {
			ID, Name  string
			DependsOn []struct{ Service string }
		}
	}
	owner.ok("GET", env+"/view", nil, &after)
	for _, r := range after.Resources {
		if r.ID == rep.ResourceID && r.Name != "Postgres" {
			t.Errorf("new database is named %q, want the old name", r.Name)
		}
		if r.ID == web && (len(r.DependsOn) != 1 || r.DependsOn[0].Service != rep.ResourceID) {
			t.Errorf("web waits for %+v, want the new database (notes %v)", r.DependsOn, rep.Notes)
		}
	}
}

// Turning pooling off deletes the pooler; services that started after it
// start after the database instead (not a 409 has_dependents).
func TestPoolerOffRepointsDependents(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	envID := owner.project("pool").Environment.ID
	env := "/v1/environments/" + envID
	web, _ := owner.stageService(envID, "web")
	var st stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"templateId": "postgres"}, &st)
	pg := st.IDs["postgres"]
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var pool struct{ Pooling struct{ ResourceID string } }
	owner.ok("PUT", "/v1/resources/"+pg+"/database/pooling", map[string]any{"enabled": true}, &pool)
	pooler := pool.Pooling.ResourceID
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{
		"dependsOn": []map[string]string{{"service": pooler, "condition": "healthy"}}}}, nil) // applies at once (instant apply)

	owner.ok("PUT", "/v1/resources/"+pg+"/database/pooling", map[string]any{"enabled": false}, nil)
	var view struct {
		Resources []struct {
			ID        string
			DependsOn []struct{ Service string }
		}
	}
	owner.ok("GET", env+"/view", nil, &view)
	for _, r := range view.Resources {
		if r.ID == web && (len(r.DependsOn) != 1 || r.DependsOn[0].Service != pg) {
			t.Errorf("web waits for %+v, want the database", r.DependsOn)
		}
	}
}
